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
 * Artifacts list page: lists GET
 * /api/v1/artifacts?mine=1 with search, review-on-latest and owned-by-me
 * filters and "Load more" paging; rows open the artifact page; the empty
 * state offers buttons, not CLI commands.
 */

import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';

import {
  PUBLISH_CHECK_CONCURRENCY,
  type ArtifactListItem,
  type ArtifactListResponse,
} from '../../client/artifacts.js';
import type { ScionPageArtifacts } from './artifacts.js';
import {
  getViewSchema,
  hasIsFlagInQuery,
  toggleIsFlagInQuery,
  type ViewSchema,
} from '../../shared/filter-query/index.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';

const ME = 'user-me';

function item(n: number, extra: Partial<ArtifactListItem> = {}): ArtifactListItem {
  const id = `00000000-0000-4000-8000-${String(n).padStart(12, '0')}`;
  return {
    id,
    ref: `scion://artifact/${id}`,
    scopeKind: 'project',
    scopeRef: 'proj-1',
    ownerKind: 'agent',
    ownerRef: 'agent-1',
    title: `Artifact ${n}`,
    currentSeq: 1,
    createdAt: '2026-10-05T12:00:00Z',
    updatedAt: '2026-10-05T12:00:00Z',
    reviewOnLatest: false,
    ...extra,
  };
}

interface Mock {
  urls: string[];
}

/**
 * Mocks fetch. pages maps a list URL's cursor ('' for the first page) to its
 * response; lookups of agents, users and projects answer from names (404
 * when absent). listStatus overrides the list response status.
 */
function mockFetch(
  pages: Record<string, ArtifactListResponse>,
  names: Record<string, string> = {},
  listStatus = 200
): Mock {
  const m: Mock = { urls: [] };
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = requestUrl(input);
      m.urls.push(url);
      if (url.startsWith('/api/v1/artifacts?')) {
        if (listStatus !== 200) {
          return Promise.resolve(
            new Response('{"error":{"code":"internal","message":"boom"}}', { status: listStatus })
          );
        }
        const cursor = new URL(url, 'http://x').searchParams.get('cursor') ?? '';
        const page = pages[cursor] ?? { artifacts: [] };
        return Promise.resolve(
          new Response(JSON.stringify(page), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      const name = names[url];
      if (name !== undefined) {
        return Promise.resolve(
          new Response(JSON.stringify({ name, displayName: name }), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(
        new Response('{"error":{"code":"forbidden","message":"denied"}}', { status: 403 })
      );
    })
  );
  return m;
}

async function settle(el: ScionPageArtifacts): Promise<void> {
  for (let i = 0; i < 20; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
}

async function mount(_flag = true): Promise<ScionPageArtifacts> {
  window.__SCION_FEATURES__ = {};
  const el = document.createElement('scion-page-artifacts') as ScionPageArtifacts;
  el.pageData = {
    path: '/artifacts',
    title: 'Artifacts',
    user: { id: ME, email: 'me@example.com', name: 'Me' },
  } as ScionPageArtifacts['pageData'];
  document.body.appendChild(el);
  await settle(el);
  return el;
}

function listUrls(m: Mock): URLSearchParams[] {
  return m.urls
    .filter((u) => u.startsWith('/api/v1/artifacts?'))
    .map((u) => new URL(u, 'http://x').searchParams);
}

function rows(el: ScionPageArtifacts): HTMLTableRowElement[] {
  return Array.from(el.shadowRoot!.querySelectorAll('tbody tr'));
}

describe('artifacts list page', () => {
  beforeAll(async () => {
    await import('./artifacts.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.useRealTimers();
    window.history.replaceState({}, '', '/artifacts');
    delete window.__SCION_FEATURES__;
  });

  it('lists the caller’s artifacts with owner, project, status and a link to each page', async () => {
    const mine = item(1, {
      ownerKind: 'user',
      ownerRef: ME,
      key: 'weekly-report',
      title: 'Weekly',
    });
    const review = item(2, { reviewOnLatest: true, title: 'Design notes' });
    const m = mockFetch(
      { '': { artifacts: [mine, review] } },
      {
        '/api/v1/agents/agent-1': 'docs-writer',
        '/api/v1/projects/proj-1': 'Web Frontend',
      }
    );
    const el = await mount(true);

    expect(listUrls(m)[0].get('mine')).toBe('1');
    expect(el.shadowRoot!.querySelector('h1')!.textContent).toBe('Artifacts');
    const r = rows(el);
    expect(r).toHaveLength(2);

    const link = r[0].querySelector('a')!;
    // The list records itself as the origin (ptone/scion#6847).
    expect(link.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${mine.id}?from=artifacts`);
    expect(link.textContent).toBe('Weekly');
    expect(r[0].querySelector('.key')!.textContent).toBe('weekly-report');
    expect(r[0].textContent).toContain('You');
    expect(r[0].querySelector('sl-badge')).toBeNull();

    expect(r[1].textContent).toContain('docs-writer');
    expect(r[1].textContent).toContain('(agent)');
    expect(r[1].textContent).toContain('Web Frontend');
    expect(r[1].querySelector('sl-badge')!.textContent).toContain('Review on latest');

    // The caller is never looked up; names are fetched once each.
    expect(m.urls.filter((u) => u.startsWith('/api/v1/users/'))).toHaveLength(0);
    expect(m.urls.filter((u) => u === '/api/v1/projects/proj-1')).toHaveLength(1);
  });

  it('S1: marks rows whose owner was deleted, with the owner struck through', async () => {
    const goneAgent = '9d0e1f2a-3b4c-4d5e-8f6a-7b8c9d0e1f2a';
    mockFetch(
      {
        '': {
          artifacts: [
            item(1, { ownerRef: goneAgent, ownerDeleted: true }),
            item(2, { ownerRef: 'agent-named', ownerDeleted: true, reviewOnLatest: true }),
            item(3),
          ],
        },
      },
      { '/api/v1/agents/agent-named': 'summary-agent' }
    );
    const el = await mount(true);
    const [r1, r2, r3] = rows(el);
    const cells = (r: HTMLTableRowElement): HTMLTableCellElement[] => Array.from(r.cells);
    // Status column: the badge, beside Review on latest.
    expect(cells(r1!)[5]!.querySelector('sl-badge.owner-deleted')!.textContent).toContain(
      'Owner deleted'
    );
    expect(cells(r1!)[5]!.textContent).not.toContain('—');
    expect(cells(r2!)[5]!.textContent).toContain('Owner deleted');
    expect(cells(r2!)[5]!.textContent).toContain('Review on latest');
    // A name that can no longer be looked up falls back to the short id.
    expect(cells(r1!)[2]!.querySelector('.owner-gone')!.textContent).toBe('9d0e1f2a…');
    expect(cells(r2!)[2]!.querySelector('.owner-gone')!.textContent).toBe('summary-agent');
    expect(cells(r3!)[2]!.querySelector('.owner-gone')).toBeNull();
    expect(cells(r3!)[5]!.querySelector('sl-badge.owner-deleted')).toBeNull();
    expect(cells(r3!)[5]!.textContent).toContain('—');
  });

  it('offers no Owner deleted status filter (deferred until the list API can filter)', async () => {
    mockFetch({ '': { artifacts: [item(1, { ownerDeleted: true })] } });
    const el = await mount(true);
    const options = Array.from(el.shadowRoot!.querySelectorAll('sl-option')).map((o) =>
      o.textContent!.trim()
    );
    expect(options).not.toContain('Owner deleted');
  });

  it('shows ids when a name lookup is not allowed', async () => {
    mockFetch({ '': { artifacts: [item(1, { ownerKind: 'user', ownerRef: 'user-other' })] } });
    const el = await mount(true);
    const r = rows(el)[0];
    expect(r.textContent).toContain('user-other');
    expect(r.textContent).toContain('proj-1');
  });

  it('opens the artifact page when a row is clicked', async () => {
    const a = item(7, { scopeRef: 'proj-9' });
    mockFetch({ '': { artifacts: [a] } });
    const paths: string[] = [];
    const onNav = (e: Event): void => {
      paths.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);
    try {
      const el = await mount(true);
      rows(el)[0].click();
      expect(paths).toEqual([`/projects/proj-9/artifacts/${a.id}?from=artifacts`]);
    } finally {
      document.removeEventListener('nav-click', onNav);
    }
  });

  it('empty state offers buttons, not CLI commands', async () => {
    mockFetch({ '': { artifacts: [] } });
    const el = await mount(true);
    const empty = el.shadowRoot!.querySelector('.empty-state')!;
    expect(empty.textContent).toContain('No Artifacts Found');
    expect(empty.textContent).not.toContain('scion ');
    expect(empty.querySelector('code, pre')).toBeNull();
    const buttons = Array.from(empty.querySelectorAll('sl-button'));
    expect(buttons.map((b) => b.textContent!.trim())).toEqual([
      'Browse projects',
      'Learn about artifacts',
    ]);
    expect(buttons[0].getAttribute('href')).toBe('/projects');
    expect(buttons[1].getAttribute('href')).toContain('/reference/artifacts/');
  });

  it('filters by search (debounced), review on latest and owned by me', async () => {
    const m = mockFetch({ '': { artifacts: [item(1)] } });
    const el = await mount(true);

    const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & { value: string };
    box.dispatchEvent(
      new CustomEvent('filter-commit', {
        detail: {
          value: 'notes q3',
          query: { mode: 'text', text: 'notes q3' },
          serverQ: 'notes q3',
        },
        bubbles: true,
        composed: true,
      })
    );
    await settle(el);
    let last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('notes q3');
    expect(listUrls(m)).toHaveLength(2);

    const chips = Array.from(el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.filter-chip'));
    const reviewChip = chips.find((c) => c.textContent?.includes('Review on latest'))!;
    reviewChip.click();
    await settle(el);
    last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('is:reviewed "notes q3"');

    const ownedChip = chips.find((c) => c.textContent?.includes('Owned by me'))!;
    ownedChip.click();
    await settle(el);
    last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('is:mine is:reviewed "notes q3"');
  });

  it('says no match, not "no artifacts", when filters exclude everything', async () => {
    mockFetch({ '': { artifacts: [] } });
    const el = await mount(true);
    tickOwned(el);
    await settle(el);
    const empty = el.shadowRoot!.querySelector('.empty-state')!;
    expect(empty.textContent).toContain('No Matching Artifacts');
    expect(empty.querySelector('sl-button')).toBeNull();
  });

  it('pages forward with next, pops the cursor stack on previous, and disables at boundaries', async () => {
    const m = mockFetch({
      '': { artifacts: [item(1), item(2)], nextCursor: 'c1.page2' },
      'c1.page2': { artifacts: [item(3), item(4)], nextCursor: 'c2.page3' },
      'c2.page3': { artifacts: [item(5)] },
    });
    const el = await mount(true);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual([
      'Artifact 1',
      'Artifact 2',
    ]);
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(false);
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 1');
    expect(listUrls(m)[0].get('limit')).toBeNull();

    // Page 1 -> Page 2
    nextButton(el)!.click();
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual([
      'Artifact 3',
      'Artifact 4',
    ]);
    expect(listUrls(m).at(-1)!.get('cursor')).toBe('c1.page2');
    expect(new URLSearchParams(window.location.search).get('cursor')).toBe('c1.page2');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(false);
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(false);
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 2');

    // Page 2 -> Page 3 (end of list)
    nextButton(el)!.click();
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual(['Artifact 5']);
    expect(listUrls(m).at(-1)!.get('cursor')).toBe('c2.page3');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(false);
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(true);
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 3');

    // Page 3 -> Page 2
    prevButton(el)!.click();
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual([
      'Artifact 3',
      'Artifact 4',
    ]);
    expect(listUrls(m).at(-1)!.get('cursor')).toBe('c1.page2');
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 2');

    // Page 2 -> Page 1
    prevButton(el)!.click();
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual([
      'Artifact 1',
      'Artifact 2',
    ]);
    expect(listUrls(m).at(-1)!.get('cursor')).toBeNull();
    expect(new URLSearchParams(window.location.search).get('cursor')).toBeNull();
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(false);
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 1');
  });

  it('resets to page 1 and clears the cursor stack when page size or filter changes', async () => {
    const m = mockFetch({
      '': { artifacts: [item(1)], nextCursor: 'c1.page2' },
      'c1.page2': { artifacts: [item(2)], nextCursor: 'c2.page3' },
    });
    const el = await mount(true);
    nextButton(el)!.click();
    await settle(el);
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 2');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(false);

    // Changing page size resets to page 1, clears cursor, and sends new limit.
    selectPageSize(el, '25');
    await settle(el);
    const afterSize = listUrls(m).at(-1)!;
    expect(afterSize.get('limit')).toBe('25');
    expect(afterSize.get('cursor')).toBeNull();
    expect(new URLSearchParams(window.location.search).get('limit')).toBe('25');
    expect(new URLSearchParams(window.location.search).get('cursor')).toBeNull();
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 1');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);

    // Navigate to page 2 again, then change filter: resets to page 1 and keeps limit=25.
    nextButton(el)!.click();
    await settle(el);
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 2');
    tickOwned(el);
    await settle(el);
    const afterFilter = listUrls(m).at(-1)!;
    expect(afterFilter.get('q')).toBe('is:mine');
    expect(afterFilter.get('cursor')).toBeNull();
    expect(afterFilter.get('limit')).toBe('25');
    expect(el.shadowRoot!.querySelector('.pagination-info')!.textContent).toBe('Page 1');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);
    expect(new URLSearchParams(window.location.search).get('cursor')).toBeNull();
  });

  it('hydrates cursor and valid limit from URL and ignores invalid limit values', async () => {
    window.history.replaceState({}, '', '/artifacts?cursor=c1.page2&limit=25');
    const m = mockFetch({
      '': { artifacts: [item(1)], nextCursor: 'c1.page2' },
      'c1.page2': { artifacts: [item(2)] },
    });
    const el = await mount(true);
    expect(listUrls(m)[0].get('cursor')).toBe('c1.page2');
    expect(listUrls(m)[0].get('limit')).toBe('25');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(false);
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(true);

    // Previous returns to page 1.
    prevButton(el)!.click();
    await settle(el);
    expect(listUrls(m).at(-1)!.get('cursor')).toBeNull();
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);
    el.remove();

    // Negative case: out-of-range / non-numeric limit falls back to default 50 (omitted on wire).
    window.history.replaceState({}, '', '/artifacts?limit=999');
    const m2 = mockFetch({ '': { artifacts: [item(1)] } });
    await mount(true);
    expect(listUrls(m2)[0].get('limit')).toBeNull();
  });

  it('shows the error with a retry', async () => {
    mockFetch({}, {}, 500);
    const el = await mount(true);
    const err = el.shadowRoot!.querySelector('.error-state')!;
    expect(err.textContent).toContain('boom');
    expect(err.querySelector('sl-button')!.textContent).toContain('Retry');
  });

  it('drops a slow response for filters that changed meanwhile', async () => {
    const list = scriptedListFetch();
    const el = await mountNoSettle();
    // First request (no filter) is held; the filter change sends a second.
    tickOwned(el);
    await settle(el);
    list.respond(1, { artifacts: [item(2, { title: 'fresh' })] });
    await settle(el);
    // The stale first response arrives last and must be ignored.
    list.respond(0, { artifacts: [item(1, { title: 'stale' })] });
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual(['fresh']);
    expect(list.urls[1].get('q')).toBe('is:mine');
  });

  it('a filter change during a page transition does not leave pagination stuck', async () => {
    const list = scriptedListFetch();
    const el = await mountNoSettle();
    list.respond(0, { artifacts: [item(1)], nextCursor: 'c1.page2' });
    await settle(el);
    nextButton(el)!.click(); // request 1, held
    await settle(el);
    tickOwned(el); // request 2
    await settle(el);
    list.respond(2, { artifacts: [item(5, { title: 'owned' })], nextCursor: 'c1.owned2' });
    await settle(el);
    list.respond(1, { artifacts: [item(9, { title: 'stale page 2' })] });
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual(['owned']);
    const next = nextButton(el)!;
    expect(next.hasAttribute('disabled')).toBe(false);
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);
    next.click(); // request 3
    await settle(el);
    expect(list.urls).toHaveLength(4);
    expect(list.urls[3].get('cursor')).toBe('c1.owned2');
    expect(list.urls[3].get('q')).toBe('is:mine');
  });

  it('a failed reload shows the error with Retry, no stale rows and no stale cursor', async () => {
    const list = scriptedListFetch();
    const el = await mountNoSettle();
    list.respond(0, { artifacts: [item(1, { title: 'unfiltered' })], nextCursor: 'c1.old' });
    await settle(el);
    tickOwned(el); // request 1
    await settle(el);
    // While the reload runs, the old cursor is gone: Next is disabled.
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(true);
    list.fail(1, 500);
    await settle(el);
    expect(rows(el)).toHaveLength(0);
    const err = el.shadowRoot!.querySelector('.error-state')!;
    expect(err.textContent).toContain('boom');
    expect(err.querySelector('sl-button')!.textContent).toContain('Retry');
    expect(nextButton(el)).toBeNull();
    // Retry reloads with the current filters and no cursor.
    (err.querySelector('sl-button') as HTMLElement).click();
    await settle(el);
    expect(list.urls[2].get('q')).toBe('is:mine');
    expect(list.urls[2].get('cursor')).toBeNull();
  });

  it('an empty page that still has a cursor keeps Next enabled, not the empty state', async () => {
    const m = mockFetch({
      '': { artifacts: [], nextCursor: 'c1.more' },
      'c1.more': { artifacts: [item(3, { title: 'further on' })] },
    });
    const el = await mount(true);
    expect(el.shadowRoot!.querySelector('.empty-state sl-button')).toBeNull();
    const interim = el.shadowRoot!.querySelector('.empty-state')!;
    expect(interim.querySelector('h2')).toBeNull();
    expect(interim.textContent!.trim()).toBe(
      'Nothing on this page. There may be more artifacts further on.'
    );
    expect(el.shadowRoot!.textContent).not.toContain('No Artifacts Found');
    expect(prevButton(el)!.hasAttribute('disabled')).toBe(true);
    expect(nextButton(el)!.hasAttribute('disabled')).toBe(false);
    nextButton(el)!.click();
    await settle(el);
    expect(rows(el).map((r) => r.querySelector('a')!.textContent)).toEqual(['further on']);
    expect(listUrls(m).at(-1)!.get('cursor')).toBe('c1.more');
  });

  it('shows the loaded count, links the home project and renders the filter box', async () => {
    mockFetch({ '': { artifacts: [item(1), item(2)], nextCursor: 'c1.x' } });
    const el = await mount(true);
    expect(el.shadowRoot!.querySelector('.count')!.textContent).toBe('Showing 2');
    const projectLink = rows(el)[0].querySelectorAll('a')[1];
    expect(projectLink.getAttribute('href')).toBe('/projects/proj-1');
    const box = el.shadowRoot!.querySelector('scion-filter-box');
    expect(box).not.toBeNull();
    expect(box!.getAttribute('view')).toBe('artifacts');
  });

  it('never shows another user’s email as their name', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.startsWith('/api/v1/artifacts?')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({ artifacts: [item(1, { ownerKind: 'user', ownerRef: 'user-x' })] }),
              { status: 200 }
            )
          );
        }
        return Promise.resolve(
          new Response(JSON.stringify({ email: 'x@example.com' }), { status: 200 })
        );
      })
    );
    const el = await mount(true);
    const r = rows(el)[0];
    expect(r.textContent).not.toContain('x@example.com');
    expect(r.textContent).toContain('user-x');
  });
});

describe('artifacts list page lifecycle', () => {
  beforeAll(async () => {
    await import('./artifacts.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    window.history.replaceState({}, '', '/artifacts');
    delete window.__SCION_FEATURES__;
  });

  it('ignores a list response that arrives after the page was removed', async () => {
    const list = scriptedListFetch();
    const el = await mountNoSettle();
    el.remove();
    list.respond(0, { artifacts: [item(1)] });
    await settle(el);
    // No rows were rendered, so no name lookups went out.
    expect(rows(el)).toHaveLength(0);
    expect(list.lookups).toHaveLength(0);
  });

  it('never looks up an empty owner or project id', async () => {
    const m = mockFetch({
      '': { artifacts: [item(1, { ownerKind: 'user', ownerRef: '', scopeRef: '' })] },
    });
    const el = await mount(true);
    expect(rows(el)).toHaveLength(1);
    // The New artifact check's project list is not a name lookup.
    const lookups = m.urls.filter(
      (u) => !u.startsWith('/api/v1/artifacts?') && !u.startsWith('/api/v1/projects?')
    );
    expect(lookups.filter((u) => /\/api\/v1\/(users|agents|projects)\/$/.test(u))).toEqual([]);
    expect(lookups).toEqual([]);
  });
});

interface ScriptedList {
  /** Query parameters of each list request, in order. */
  urls: URLSearchParams[];
  /** URLs of every other request (name lookups). */
  lookups: string[];
  respond(n: number, body: ArtifactListResponse): void;
  fail(n: number, status: number): void;
}

/** A fetch whose n-th list request waits until the test answers it. */
function scriptedListFetch(): ScriptedList {
  const waiting: ((r: Response) => void)[] = [];
  const answered: Response[] = [];
  const s: ScriptedList = {
    urls: [],
    lookups: [],
    respond(n, body) {
      settleRequest(n, new Response(JSON.stringify(body), { status: 200 }));
    },
    fail(n, status) {
      settleRequest(n, new Response('{"error":{"code":"internal","message":"boom"}}', { status }));
    },
  };
  function settleRequest(n: number, res: Response): void {
    if (waiting[n]) waiting[n](res);
    else answered[n] = res;
  }
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL) => {
      const url = requestUrl(input);
      // The New artifact check's project list is not a name lookup.
      if (url.startsWith('/api/v1/projects?')) {
        return Promise.resolve(new Response('{}', { status: 404 }));
      }
      if (!url.startsWith('/api/v1/artifacts?')) {
        s.lookups.push(url);
        return Promise.resolve(new Response('{}', { status: 404 }));
      }
      const n = s.urls.length;
      s.urls.push(new URL(url, 'http://x').searchParams);
      if (answered[n]) return Promise.resolve(answered[n]);
      return new Promise<Response>((resolve) => (waiting[n] = resolve));
    })
  );
  return s;
}

async function mountNoSettle(): Promise<ScionPageArtifacts> {
  window.__SCION_FEATURES__ = {};
  const el = document.createElement('scion-page-artifacts') as ScionPageArtifacts;
  el.pageData = { path: '/artifacts', title: 'Artifacts' } as ScionPageArtifacts['pageData'];
  document.body.appendChild(el);
  await el.updateComplete;
  return el;
}

function tickOwned(el: ScionPageArtifacts): void {
  const chips = Array.from(el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.filter-chip'));
  const owned = chips.find((c) => c.textContent?.includes('Owned by me'))!;
  owned.click();
}

function prevButton(el: ScionPageArtifacts): HTMLElement | null {
  return el.shadowRoot!.querySelector('.pagination-prev');
}

function nextButton(el: ScionPageArtifacts): HTMLElement | null {
  return el.shadowRoot!.querySelector('.pagination-next');
}

function selectPageSize(el: ScionPageArtifacts, value: string): void {
  const select = el.shadowRoot!.querySelector('.pagination-size-select') as HTMLElement & {
    value: string;
  };
  select.value = value;
  select.dispatchEvent(new Event('sl-change', { bubbles: true, composed: true }));
}

describe('artifacts list page sharing', () => {
  beforeAll(async () => {
    await import('./artifacts.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    window.history.replaceState({}, '', '/artifacts');
    delete window.__SCION_FEATURES__;
  });

  it('says why each artifact is visible and filters to shared with me', async () => {
    const m = mockFetch({
      '': {
        artifacts: [
          item(1, { access: 'owned', ownerKind: 'user', ownerRef: ME }),
          item(2, { access: 'project' }),
          item(3, { access: 'shared' }),
        ],
      },
    });
    const el = await mount(true);
    const r = rows(el);
    expect(r.map((row) => row.querySelector('sl-badge')!.textContent!.trim())).toEqual([
      'Owned',
      'Project',
      'Shared with you',
    ]);

    const chips = Array.from(el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.filter-chip'));
    const owned = chips.find((c) => c.textContent?.includes('Owned by me'))!;
    const shared = chips.find((c) => c.textContent?.includes('Shared with me'))!;
    expect(shared.textContent).toContain('Shared with me');
    shared.click();
    await settle(el);
    let last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('is:shared');

    // The two filters exclude each other.
    owned.click();
    await settle(el);
    last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('is:mine');
  });

  it('marks rows whose project was deleted and offers Move only to who may move', async () => {
    const movable = item(1, { scopeRef: 'gone-1', scopeDeleted: true, canManage: true });
    const readOnly = item(2, { scopeRef: 'gone-2', scopeDeleted: true });
    const m = mockFetch({ '': { artifacts: [movable, readOnly] } });
    const el = await mount(true);
    const [r1, r2] = rows(el);
    expect(r1.textContent).toContain('Deleted project');
    expect(r2.textContent).toContain('Deleted project');
    expect(r1.querySelector('a.move')).not.toBeNull();
    expect(r2.querySelector('a.move')).toBeNull();
    // A deleted project is not looked up.
    expect(m.urls.filter((u) => u.startsWith('/api/v1/projects/'))).toEqual([]);

    const dialog = el.shadowRoot!.querySelector('scion-artifact-move-dialog') as HTMLElement & {
      open: boolean;
      homeDeleted: boolean;
    };
    expect(dialog.open).toBe(false);
    expect(dialog.homeDeleted).toBe(true);
    (r1.querySelector('a.move') as HTMLElement).click();
    await settle(el);
    expect(dialog.open).toBe(true);
    // Opening the dialog does not navigate to the artifact.
    expect(window.location.pathname).not.toContain(movable.id);

    // A finished move turns the row into a normal one in its new project.
    dialog.dispatchEvent(
      new CustomEvent('artifact-moved', {
        detail: { ...movable, scopeRef: 'proj-9', scopeDeleted: undefined, canManage: undefined },
      })
    );
    await settle(el);
    expect(dialog.open).toBe(false);
    const moved = rows(el)[0];
    expect(moved.textContent).not.toContain('Deleted project');
    expect(moved.querySelector('a.move')).toBeNull();
    expect(moved.querySelector('a[href="/projects/proj-9"]')).not.toBeNull();
  });
});

describe('artifacts list page: New artifact (ptone/scion#5477)', () => {
  beforeAll(async () => {
    await import('./artifacts.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
  });

  const json = (body: unknown, status = 200): Response =>
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });

  /**
   * Mocks fetch: an empty artifact list, the projects the caller can see
   * (or projectsStatus; 'hang' never answers), answering ?slug= with the
   * matching project, and canCreate per project id in publishable (ids in
   * hold never answer). signals collects the canCreate requests' signals.
   */
  function mockPublish(
    projects: Array<{ id: string; name: string; slug: string }>,
    publishable: Set<string>,
    projectsStatus: number | 'hang' = 200,
    opts: { hold?: Set<string>; signals?: AbortSignal[] } = {}
  ): Mock {
    const m: Mock = { urls: [] };
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url = requestUrl(input);
        m.urls.push(url);
        if (url.startsWith('/api/v1/projects?')) {
          if (projectsStatus === 'hang') return new Promise<Response>(() => {});
          if (projectsStatus !== 200) {
            return Promise.resolve(
              json({ error: { code: 'internal', message: 'boom' } }, projectsStatus)
            );
          }
          const slug = new URL(url, 'http://x').searchParams.get('slug');
          return Promise.resolve(
            json({ projects: slug ? projects.filter((p) => p.slug === slug) : projects })
          );
        }
        if (url.startsWith('/api/v1/artifacts?')) {
          const scope = new URL(url, 'http://x').searchParams.get('scope');
          if (!scope) return Promise.resolve(json({ artifacts: [] }));
          if (init?.signal) opts.signals?.push(init.signal);
          if (opts.hold?.has(scope)) return new Promise<Response>(() => {});
          return Promise.resolve(json({ artifacts: [], canCreate: publishable.has(scope) }));
        }
        return Promise.resolve(json({ error: { code: 'forbidden', message: 'denied' } }, 403));
      })
    );
    return m;
  }

  const GLOBAL = { id: 'g-1', name: 'Global', slug: 'global' };
  const WEB = { id: 'w-1', name: 'Web', slug: 'web' };

  function newButton(el: ScionPageArtifacts): HTMLElement {
    return el.shadowRoot!.querySelector('.header sl-button.new-artifact') as HTMLElement;
  }

  /** Shoelace is not registered here: read the attribute Lit sets. */
  function disabled(e: Element): boolean {
    return e.hasAttribute('disabled');
  }

  function scopedChecks(m: Mock): string[] {
    return listUrls(m)
      .map((p) => p.get('scope'))
      .filter((s): s is string => !!s);
  }

  it('enables New artifact after one lookup and one check of the global project', async () => {
    const others = Array.from({ length: 10 }, (_, i) => ({
      id: `p-${i}`,
      name: `P${i}`,
      slug: `p${i}`,
    }));
    const m = mockPublish([...others, GLOBAL], new Set(['g-1', ...others.map((p) => p.id)]));
    const el = await mount(true);
    const btn = newButton(el);
    expect(btn.textContent).toContain('New artifact');
    expect(disabled(btn)).toBe(false);
    expect(el.shadowRoot!.querySelector('sl-tooltip')).toBeNull();
    // Only global is checked, and the project list is never paged: the one
    // request is the exact lookup by slug (and has no mine=true, which
    // would mean owned projects only).
    expect(scopedChecks(m)).toEqual(['g-1']);
    const projectCalls = m.urls.filter((u) => u.startsWith('/api/v1/projects?'));
    expect(projectCalls).toEqual(['/api/v1/projects?slug=global&limit=1']);
  });

  it('when global is not publishable, pages the projects and stops at the first pass', async () => {
    const others = Array.from({ length: 20 }, (_, i) => ({
      id: `p-${String(i).padStart(2, '0')}`,
      name: `P${String(i).padStart(2, '0')}`,
      slug: `p${i}`,
    }));
    const m = mockPublish([...others, GLOBAL], new Set(['p-00', 'p-15']));
    const el = await mount(true);
    expect(disabled(newButton(el))).toBe(false);
    const checks = scopedChecks(m);
    expect(checks[0]).toBe('g-1');
    // The paged list holds global too, but it is not checked again.
    expect(checks.filter((c) => c === 'g-1')).toHaveLength(1);
    // Global, then one pool's worth: not all twenty.
    expect(checks.length).toBeLessThanOrEqual(1 + PUBLISH_CHECK_CONCURRENCY);
    const projectCalls = m.urls.filter((u) => u.startsWith('/api/v1/projects?'));
    expect(projectCalls).toEqual([
      '/api/v1/projects?slug=global&limit=1',
      '/api/v1/projects?limit=200',
    ]);
  });

  it('cancels the running check when the page is removed', async () => {
    const signals: AbortSignal[] = [];
    mockPublish([GLOBAL], new Set(['g-1']), 200, { hold: new Set(['g-1']), signals });
    const el = await mount(true);
    expect(signals).toHaveLength(1);
    expect(signals[0].aborted).toBe(false);
    el.remove();
    expect(signals[0].aborted).toBe(true);
  });

  it('a stale check from an earlier mount cannot overwrite a newer result', async () => {
    // The first mount's project list answers only after the second mount's
    // check has finished, and would say "nowhere".
    let releaseFirst: (r: Response) => void = () => {};
    let call = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        if (url.startsWith('/api/v1/projects?')) {
          call++;
          if (call === 1) return new Promise<Response>((r) => (releaseFirst = r));
          return Promise.resolve(json({ projects: [GLOBAL] }));
        }
        if (url.startsWith('/api/v1/artifacts?')) {
          const scope = new URL(url, 'http://x').searchParams.get('scope');
          return Promise.resolve(json({ artifacts: [], canCreate: scope === 'g-1' }));
        }
        return Promise.resolve(json({}, 404));
      })
    );
    const el = await mount(true);
    el.remove();
    document.body.appendChild(el);
    await settle(el);
    expect(disabled(newButton(el))).toBe(false);
    releaseFirst(json({ projects: [] }));
    await settle(el);
    expect(disabled(newButton(el))).toBe(false);
    expect(el.shadowRoot!.querySelector('sl-tooltip')).toBeNull();
  });

  it('follows the dialog when its finished load finds nowhere to publish', async () => {
    mockPublish([GLOBAL], new Set(['g-1']), 500);
    const el = await mount(true);
    expect(disabled(newButton(el))).toBe(false);
    const dialog = el.shadowRoot!.querySelector('scion-artifact-publish-dialog')!;
    dialog.dispatchEvent(new CustomEvent('artifact-publish-choices', { detail: { count: 0 } }));
    await settle(el);
    expect(disabled(newButton(el))).toBe(true);
    expect(el.shadowRoot!.querySelector('sl-tooltip')).not.toBeNull();
  });

  it('opens the publish dialog with the project picker', async () => {
    mockPublish([GLOBAL], new Set(['g-1']));
    const el = await mount(true);
    const dialog = el.shadowRoot!.querySelector('scion-artifact-publish-dialog') as HTMLElement & {
      open: boolean;
      chooseProject: boolean;
    };
    expect(dialog.chooseProject).toBe(true);
    expect(dialog.open).toBe(false);
    newButton(el).click();
    await settle(el);
    expect(dialog.open).toBe(true);
  });

  it('disables New artifact with an explanation when there is nowhere to publish', async () => {
    mockPublish([GLOBAL, WEB], new Set());
    const el = await mount(true);
    expect(disabled(newButton(el))).toBe(true);
    const tip = el.shadowRoot!.querySelector('sl-tooltip')!;
    expect(tip.getAttribute('content')).toContain("can't publish in any of your projects");
    // The wrapper takes focus and is a named, disabled button, so the reason
    // is reachable from the keyboard and read out.
    const wrap = tip.querySelector('[tabindex="0"]')!;
    expect(wrap.getAttribute('role')).toBe('button');
    expect(wrap.getAttribute('aria-disabled')).toBe('true');
    expect(wrap.getAttribute('aria-label')).toContain("can't publish");
    // The empty state says it too.
    expect(el.shadowRoot!.querySelector('.empty-state .nowhere')!.textContent).toContain(
      "can't publish"
    );
  });

  it('disables New artifact for a user with no projects', async () => {
    mockPublish([], new Set());
    const el = await mount(true);
    expect(disabled(newButton(el))).toBe(true);
    expect(el.shadowRoot!.querySelector('sl-tooltip')).not.toBeNull();
  });

  it('keeps New artifact disabled, without the explanation, while checking', async () => {
    mockPublish([GLOBAL], new Set(['g-1']), 'hang');
    const el = await mount(true);
    expect(disabled(newButton(el))).toBe(true);
    expect(el.shadowRoot!.querySelector('sl-tooltip')).toBeNull();
  });

  it('enables New artifact when the check fails (the dialog shows why)', async () => {
    mockPublish([GLOBAL], new Set(['g-1']), 500);
    const el = await mount(true);
    expect(disabled(newButton(el))).toBe(false);
  });

  it('lands on the new artifact page after publishing', async () => {
    mockPublish([GLOBAL], new Set(['g-1']));
    const el = await mount(true);
    const paths: string[] = [];
    const onNav = (e: Event): void => {
      paths.push((e as CustomEvent<{ path: string }>).detail.path);
    };
    document.addEventListener('nav-click', onNav);
    const dialog = el.shadowRoot!.querySelector('scion-artifact-publish-dialog')!;
    dialog.dispatchEvent(
      new CustomEvent('artifact-published', {
        detail: { artifact: { id: 'new-1', scopeRef: 'g-1' }, version: { seq: 1 } },
      })
    );
    await settle(el);
    document.removeEventListener('nav-click', onNav);
    expect(paths).toEqual(['/projects/g-1/artifacts/new-1?from=artifacts']);
  });
});

describe('artifacts list page unified filter box', () => {
  beforeAll(async () => {
    await import('./artifacts.js');
  }, 30_000);

  afterEach(() => {
    document.body.innerHTML = '';
    vi.unstubAllGlobals();
    vi.useRealTimers();
    window.history.replaceState({}, '', '/artifacts');
    delete window.__SCION_FEATURES__;
  });

  async function mountWithDialect(initialSearch = ''): Promise<ScionPageArtifacts> {
    window.history.replaceState({}, '', `/artifacts${initialSearch}`);
    window.__SCION_FEATURES__ = {};
    const el = document.createElement('scion-page-artifacts') as ScionPageArtifacts;
    el.pageData = {
      path: '/artifacts',
      title: 'Artifacts',
      user: { id: ME, email: 'me@example.com', name: 'Me' },
    } as ScionPageArtifacts['pageData'];
    document.body.appendChild(el);
    await settle(el);
    return el;
  }

  it('renders <scion-filter-box> and query-editing chips instead of legacy select/checkboxes', async () => {
    const m = mockFetch({ '': { artifacts: [item(1)] } });
    const el = await mountWithDialect();
    const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
      view: string;
      value: string;
    };
    expect(box).not.toBeNull();
    expect(box.view).toBe('artifacts');
    expect(el.shadowRoot!.querySelector('.filter-bar sl-select')).toBeNull();
    expect(el.shadowRoot!.querySelector('.filter-bar sl-checkbox')).toBeNull();

    const chips = Array.from(el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.filter-chip'));
    expect(chips.map((c) => c.textContent?.trim())).toEqual([
      'Review on latest',
      'My drafts',
      'Owned by me',
      'Shared with me',
    ]);
    expect(chips.every((c) => c.getAttribute('aria-pressed') === 'false')).toBe(true);

    // Click "Review on latest" -> adds is:reviewed and reloads with q=is:reviewed (no legacy params).
    chips[0].click();
    await settle(el);
    expect(box.value).toBe('is:reviewed');
    expect(chips[0].getAttribute('aria-pressed')).toBe('true');
    expect(new URLSearchParams(window.location.search).get('q')).toBe('is:reviewed');
    let last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('is:reviewed');
    expect(last.get('review_on_latest')).toBeNull();
    expect(last.get('review_pending')).toBeNull();

    // Click "Owned by me" -> adds is:mine alongside is:reviewed.
    chips[2].click();
    await settle(el);
    expect(box.value).toBe('is:mine is:reviewed');
    expect(chips[0].getAttribute('aria-pressed')).toBe('true');
    expect(chips[2].getAttribute('aria-pressed')).toBe('true');

    // Click "Shared with me" -> replaces mutually exclusive is:mine with is:shared, keeping is:reviewed.
    chips[3].click();
    await settle(el);
    expect(box.value).toBe('is:shared is:reviewed');
    expect(chips[2].getAttribute('aria-pressed')).toBe('false');
    expect(chips[3].getAttribute('aria-pressed')).toBe('true');
    last = listUrls(m).at(-1)!;
    expect(last.get('q')).toBe('is:reviewed is:shared');
    expect(last.get('shared')).toBeNull();
    expect(last.get('owner')).toBeNull();

    // Clicking "Shared with me" again toggles it off, leaving is:reviewed.
    chips[3].click();
    await settle(el);
    expect(box.value).toBe('is:reviewed');
  });

  it('restores ?q= from the URL on load and updates on filter-commit', async () => {
    const m = mockFetch({ '': { artifacts: [item(1)] } });
    const el = await mountWithDialect('?q=project%3Aweb-app');
    const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
    };
    expect(box.value).toBe('project:web-app');
    expect(listUrls(m)[0].get('q')).toBe('project:web-app');

    // Commit a new query from the filter box.
    box.dispatchEvent(
      new CustomEvent('filter-commit', {
        detail: {
          value: 'is:reviewed report',
          query: {
            mode: 'structured',
            terms: [{ key: 'is', values: ['reviewed'], negate: false, offset: 0, length: 11 }],
            text: 'report',
          },
          serverQ: 'is:reviewed report',
        },
        bubbles: true,
        composed: true,
      })
    );
    await settle(el);
    expect(new URLSearchParams(window.location.search).get('q')).toBe('is:reviewed report');
    expect(listUrls(m).at(-1)!.get('q')).toBe('is:reviewed report');
  });

  it('toggles is: flags while preserving other terms and quoted text', () => {
    const schema = getViewSchema('artifacts') as ViewSchema;
    expect(hasIsFlagInQuery('is:reviewed project:p1', 'reviewed', schema)).toBe(true);
    expect(hasIsFlagInQuery('-is:reviewed project:p1', 'reviewed', schema)).toBe(false);
    expect(toggleIsFlagInQuery('', 'reviewed', [], schema)).toBe('is:reviewed');
    expect(toggleIsFlagInQuery('is:reviewed project:p1', 'reviewed', [], schema)).toBe(
      'project:p1'
    );
    expect(toggleIsFlagInQuery('is:mine project:p1', 'shared', ['mine'], schema)).toBe(
      'is:shared project:p1'
    );
    expect(toggleIsFlagInQuery('report', 'mine', ['shared'], schema)).toBe('is:mine report');
  });

  it('migrates legacy drill-in params to ?q=, strips them from URL, and stays clear after reload', async () => {
    const m = mockFetch({ '': { artifacts: [item(1)] } });
    const el = await mountWithDialect('?review_pending=1&owner=me');
    const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
    };
    expect(box.value).toBe('is:reviewed is:mine');
    const paramsAfterMount = new URLSearchParams(window.location.search);
    expect(paramsAfterMount.get('q')).toBe('is:reviewed is:mine');
    expect(paramsAfterMount.get('review_pending')).toBeNull();
    expect(paramsAfterMount.get('owner')).toBeNull();
    expect(listUrls(m)[0].get('q')).toBe('is:mine is:reviewed');

    // Clear the filter via filter-commit and simulate a reload (remount).
    box.dispatchEvent(
      new CustomEvent('filter-commit', {
        detail: { value: '', query: { mode: 'text', text: '' }, serverQ: '' },
        bubbles: true,
        composed: true,
      })
    );
    await settle(el);
    expect(window.location.search).toBe('');

    el.remove();
    const reloaded = document.createElement('scion-page-artifacts') as ScionPageArtifacts;
    reloaded.pageData = {
      path: '/artifacts',
      title: 'Artifacts',
      user: { id: ME, email: 'me@example.com', name: 'Me' },
    } as ScionPageArtifacts['pageData'];
    document.body.appendChild(reloaded);
    await settle(reloaded);
    const reloadedBox = reloaded.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
    };
    expect(reloadedBox.value).toBe('');
    expect(listUrls(m).at(-1)!.get('q')).toBeNull();
  });

  it('prefers ?q= over legacy drill-in params when both are present', async () => {
    const m = mockFetch({ '': { artifacts: [item(1)] } });
    const el = await mountWithDialect('?q=project%3Aweb-app&review_pending=1&owner=me');
    const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
    };
    expect(box.value).toBe('project:web-app');
    expect(listUrls(m)[0].get('q')).toBe('project:web-app');
  });

  it('supports owner:agent:<id> in the filter box, migrates ?owner=agent:<id>, and suggests agent owners by name or short ID', async () => {
    const resolvedId = '0f90700d-6238-4abc-9def-1234567890ab';
    const unresolvedId = 'aaaaaaaa-bbbb-4ccc-8ddd-eeeeeeeeeeee';
    const resolvedItem = item(1, { ownerKind: 'agent', ownerRef: resolvedId });
    const unresolvedItem = item(2, { ownerKind: 'agent', ownerRef: unresolvedId });
    const m = mockFetch(
      {
        '': { artifacts: [resolvedItem, unresolvedItem] },
        [`q=owner%3Aagent%3A${resolvedId}`]: { artifacts: [resolvedItem, unresolvedItem] },
      },
      { [`/api/v1/agents/${resolvedId}`]: 'planner-bot' }
    );
    const el = await mountWithDialect(`?owner=agent:${resolvedId}`);
    const box = el.shadowRoot!.querySelector('scion-filter-box') as HTMLElement & {
      value: string;
      valueSuggestions?: (
        key: string
      ) => Array<string | { value: string; label?: string; help?: string }>;
    };
    expect(box.value).toBe(`owner:agent:${resolvedId}`);
    const paramsAfterMount = new URLSearchParams(window.location.search);
    expect(paramsAfterMount.get('q')).toBe(`owner:agent:${resolvedId}`);
    expect(paramsAfterMount.get('owner')).toBeNull();
    expect(listUrls(m)[0].get('q')).toBe(`owner:agent:${resolvedId}`);
    expect(box.valueSuggestions?.('owner')).toEqual([
      { value: `agent:${resolvedId}`, label: 'planner-bot', help: 'agent' },
      { value: `agent:${unresolvedId}`, label: 'aaaaaaaa…', help: 'agent' },
    ]);

    // Typing owner:plan shows the resolved agent name and selecting it inserts agent:<uuid>.
    const input = box.shadowRoot!.querySelector('input')!;
    input.value = 'owner:plan';
    input.setSelectionRange(10, 10);
    input.dispatchEvent(new Event('input', { bubbles: true }));
    await (box as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    const opts = Array.from(box.shadowRoot!.querySelectorAll('[role="option"]'));
    expect(opts).toHaveLength(1);
    expect(opts[0].querySelector('.option-label')?.textContent).toBe('planner-bot');
    expect(opts[0].querySelector('.option-help')?.textContent).toBe('agent');
    opts[0].dispatchEvent(new MouseEvent('mousedown', { bubbles: true, cancelable: true }));
    await (box as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(box.value).toBe(`owner:agent:${resolvedId}`);

    // Filter box parses owner:agent:<id> as a structured server term via the artifacts schema.
    const schema = getViewSchema('artifacts') as ViewSchema;
    expect(schema.keys.some((k) => k.name === 'owner')).toBe(true);
    box.dispatchEvent(
      new CustomEvent('filter-commit', {
        detail: {
          value: 'owner:agent:agent-99',
          query: {
            mode: 'structured',
            terms: [
              { key: 'owner', values: ['agent:agent-99'], negate: false, offset: 0, length: 20 },
            ],
          },
          serverQ: 'owner:agent:agent-99',
        },
        bubbles: true,
        composed: true,
      })
    );
    await settle(el);
    expect(listUrls(m).at(-1)!.get('q')).toBe('owner:agent:agent-99');
  });
});
