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

import type { PageData } from '../shared/types.js';
import {
  currentDocumentTiming,
  initialPageDataFor,
  MAX_SSR_PAGE_DATA_AGE_MS,
  readInitialPageData,
  setInitialPageData,
  takeInitialPageData,
  type DocumentTiming,
} from './ssr-page-data.js';

const user = { id: 'u-1', email: 'u@example.com', name: 'U' };
const payload: PageData = {
  path: '/projects/p-1',
  title: 'Scion',
  user,
  data: { id: 'p-1', name: 'Project One' },
};
const fresh: DocumentTiming = { msSinceNavigationStart: 100, navigationType: 'navigate' };
const at = (ms: number, navigationType: string | null = 'navigate'): DocumentTiming => ({
  msSinceNavigationStart: ms,
  navigationType,
});

describe('initialPageDataFor', () => {
  it('hands over the payload for the same path and user on a young document', () => {
    expect(initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, fresh)).toBe(payload.data);
    expect(initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(100, 'reload'))).toBe(
      payload.data
    );
  });

  it('returns nothing without a payload or without data', () => {
    expect(initialPageDataFor(null, '/projects/p-1', { id: 'u-1' }, fresh)).toBeUndefined();
    expect(
      initialPageDataFor({ ...payload, data: undefined }, '/projects/p-1', { id: 'u-1' }, fresh)
    ).toBeUndefined();
  });

  it('returns nothing for a different path (client navigation elsewhere)', () => {
    expect(initialPageDataFor(payload, '/projects/p-2', { id: 'u-1' }, fresh)).toBeUndefined();
    expect(initialPageDataFor(payload, '/projects/p-1?x=1', { id: 'u-1' }, fresh)).toBeUndefined();
  });

  it('returns nothing for a different user, no user, or a payload without a user', () => {
    expect(initialPageDataFor(payload, '/projects/p-1', { id: 'u-2' }, fresh)).toBeUndefined();
    expect(initialPageDataFor(payload, '/projects/p-1', null, fresh)).toBeUndefined();
    expect(initialPageDataFor(payload, '/projects/p-1', { id: '' }, fresh)).toBeUndefined();
    expect(
      initialPageDataFor({ ...payload, user: undefined }, '/projects/p-1', { id: 'u-1' }, fresh)
    ).toBeUndefined();
    expect(
      initialPageDataFor(
        { ...payload, user: { ...user, id: '' } },
        '/projects/p-1',
        { id: '' },
        fresh
      )
    ).toBeUndefined();
  });

  it('returns nothing once the document is older than the age bound', () => {
    expect(
      initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(MAX_SSR_PAGE_DATA_AGE_MS))
    ).toBe(payload.data);
    expect(
      initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(MAX_SSR_PAGE_DATA_AGE_MS + 1))
    ).toBeUndefined();
    expect(initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(NaN))).toBeUndefined();
    expect(initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(-1))).toBeUndefined();
  });

  it('returns nothing for a back or forward navigation, or an unknown navigation type', () => {
    expect(
      initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(100, 'back_forward'))
    ).toBeUndefined();
    expect(
      initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(100, null))
    ).toBeUndefined();
    expect(
      initialPageDataFor(payload, '/projects/p-1', { id: 'u-1' }, at(100, 'prerender'))
    ).toBeUndefined();
  });
});

describe('takeInitialPageData', () => {
  afterEach(() => setInitialPageData(null));

  it('hands the payload to the first matching render only', () => {
    setInitialPageData(payload);
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toBe(payload.data);
    // A later client-side navigation back to the same path gets nothing.
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toBeUndefined();
  });

  it('a mismatched first render leaves nothing for a later navigation to the payload path', () => {
    setInitialPageData(payload);
    expect(takeInitialPageData('/', { id: 'u-1' }, fresh)).toBeUndefined();
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toBeUndefined();
  });

  it('a first render with a query string does not match the payload path, and clears it', () => {
    setInitialPageData(payload);
    expect(takeInitialPageData('/projects/p-1?view=list', { id: 'u-1' }, fresh)).toBeUndefined();
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toBeUndefined();
  });

  it('a back or forward first render gets nothing and clears the payload', () => {
    setInitialPageData(payload);
    expect(
      takeInitialPageData('/projects/p-1', { id: 'u-1' }, at(100, 'back_forward'))
    ).toBeUndefined();
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toBeUndefined();
  });
});

describe('currentDocumentTiming', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    setInitialPageData(null);
  });

  it('reports an unknown navigation type when there is no navigation entry', () => {
    vi.spyOn(performance, 'getEntriesByType').mockReturnValue([]);
    expect(currentDocumentTiming().navigationType).toBeNull();
  });

  it('reports an unknown navigation type, without throwing, when the API throws', () => {
    vi.spyOn(performance, 'getEntriesByType').mockImplementation(() => {
      throw new Error('unsupported');
    });
    expect(() => currentDocumentTiming()).not.toThrow();
    expect(currentDocumentTiming().navigationType).toBeNull();
  });

  it('reports back_forward, and the default timing then refuses the payload', () => {
    vi.spyOn(performance, 'getEntriesByType').mockReturnValue([
      { type: 'back_forward' } as unknown as PerformanceEntry,
    ]);
    vi.spyOn(performance, 'now').mockReturnValue(100);
    expect(currentDocumentTiming()).toEqual({
      msSinceNavigationStart: 100,
      navigationType: 'back_forward',
    });
    setInitialPageData(payload);
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' })).toBeUndefined();
  });

  it('a navigate entry on a young document lets the default timing hand over the payload', () => {
    vi.spyOn(performance, 'getEntriesByType').mockReturnValue([
      { type: 'navigate' } as unknown as PerformanceEntry,
    ]);
    vi.spyOn(performance, 'now').mockReturnValue(100);
    setInitialPageData(payload);
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' })).toBe(payload.data);
  });
});

describe('readInitialPageData with the hub shell layout', () => {
  afterEach(() => {
    vi.restoreAllMocks();
    setInitialPageData(null);
  });

  // The hub shell: the entry module script is in the head, __SCION_DATA__
  // is the last element of the body. Values are escaped the way the hub
  // escapes them (\u003c for "<", and so on).
  const shell = (data: string): string => `<!DOCTYPE html>
<html lang="en">
<head>
    <link rel="modulepreload" href="/assets/lit-BwvvpRRW.js">
    <script type="module" src="/assets/main.js"></script>
</head>
<body>
    <div id="app"><scion-app></scion-app></div>

    <script id="__SCION_DATA__" type="application/json">${data}</script>
</body>
</html>`;

  const parse = (html: string): Document => new DOMParser().parseFromString(html, 'text/html');

  it('reads the payload from the end of the body and hands it to the first render', () => {
    const doc = parse(
      shell(
        '{"path":"/projects/p-1","title":"Scion","user":{"id":"u-1","email":"u@example.com","name":"U"},' +
          '"data":{"id":"p-1","name":"\\u003c/script\\u003e Project One"}}'
      )
    );
    const read = readInitialPageData(doc);
    expect(read?.path).toBe('/projects/p-1');
    expect(read?.data).toEqual({ id: 'p-1', name: '</script> Project One' });

    setInitialPageData(read);
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toEqual({
      id: 'p-1',
      name: '</script> Project One',
    });
    expect(takeInitialPageData('/projects/p-1', { id: 'u-1' }, fresh)).toBeUndefined();
  });

  it('returns null when the shell has no data script', () => {
    vi.spyOn(console, 'warn').mockImplementation(() => {});
    expect(readInitialPageData(parse('<html><head></head><body></body></html>'))).toBeNull();
  });

  it('maps hub user.avatarUrl to user.avatar during SSR hydration', () => {
    const doc = parse(
      shell(
        '{"path":"/","title":"Scion","user":{"id":"u-1","email":"p@example.com","name":"Preston",' +
          '"avatarUrl":"https://lh3.googleusercontent.com/a/example-photo"}}'
      )
    );
    const read = readInitialPageData(doc);
    expect(read?.user?.avatar).toBe('https://lh3.googleusercontent.com/a/example-photo');
  });

  it('leaves user.avatar undefined when neither avatar nor avatarUrl is present', () => {
    const doc = parse(
      shell(
        '{"path":"/","title":"Scion","user":{"id":"u-1","email":"p@example.com","name":"Preston"}}'
      )
    );
    const read = readInitialPageData(doc);
    expect(read?.user?.avatar).toBeUndefined();
  });

  it('returns null, without throwing, for a payload that does not parse', () => {
    vi.spyOn(console, 'error').mockImplementation(() => {});
    expect(readInitialPageData(parse(shell('{"path":')))).toBeNull();
  });
});
