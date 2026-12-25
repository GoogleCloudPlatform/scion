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

import { afterEach, describe, expect, it, vi } from 'vitest';

import {
  artifactDownloadUrl,
  artifactFileUrl,
  artifactListUrl,
  artifactPagePath,
  baseName,
  canPublishIn,
  defaultProjectChoice,
  expiryImpact,
  filterPublishable,
  formatArtifactRef,
  formatBytes,
  isInlineType,
  linkLifetimeChoices,
  findGlobalProject,
  listReadableProjects,
  listProjectArtifacts,
  newTabViewUrl,
  orderArtifactRefs,
  parseArtifactPagePath,
  PublishError,
  publishErrorMessage,
  publishFiles,
  PUBLISH_CHECK_CONCURRENCY,
  READABLE_PROJECTS_CAP,
  rendererFor,
  sha256Hex,
  subscribeArtifactChanges,
  createdLinkUrl,
  type ArtifactChangeEvent,
  shareLinkUrl,
  sortProjectChoices,
  type ArtifactGrant,
  type ProjectChoice,
  type MessageArtifactRef,
  type ShareLink,
} from './artifacts.js';
import { requestUrl } from './__fixtures__/request-url.js';

describe('rendererFor', () => {
  it('maps media types to renderers', () => {
    expect(rendererFor('text/markdown')).toBe('markdown');
    expect(rendererFor('text/plain')).toBe('text');
    expect(rendererFor('application/json')).toBe('text');
    expect(rendererFor('text/csv')).toBe('text');
    expect(rendererFor('image/png')).toBe('image');
    expect(rendererFor('IMAGE/JPEG')).toBe('image');
  });

  it('renders HTML only in its own sandboxed view, and other active content not at all', () => {
    expect(rendererFor('text/html')).toBe('html');
    expect(rendererFor('image/svg+xml')).toBe('download');
    expect(rendererFor('application/pdf')).toBe('download');
    expect(rendererFor('application/octet-stream')).toBe('download');
  });
});

describe('artifactFileUrl', () => {
  it('builds current and versioned file URLs', () => {
    expect(artifactFileUrl('a1', 0, 'design.md')).toBe('/api/v1/artifacts/a1/files/design.md');
    expect(artifactFileUrl('a1', 2, 'dir/a b.md', true)).toBe(
      '/api/v1/artifacts/a1/versions/2/files/dir/a%20b.md?stream=1'
    );
  });

  it('escapes each path segment', () => {
    expect(artifactFileUrl('a/1', 0, 'x?y#z.md')).toBe(
      '/api/v1/artifacts/a%2F1/files/x%3Fy%23z.md'
    );
  });

  it('builds forced-download URLs with ?download=1', () => {
    expect(artifactDownloadUrl('a1', 0, 'design.md')).toBe(
      '/api/v1/artifacts/a1/files/design.md?download=1'
    );
    expect(artifactDownloadUrl('a1', 2, 'dir/a b.md')).toBe(
      '/api/v1/artifacts/a1/versions/2/files/dir/a%20b.md?download=1'
    );
  });
});

describe('linkLifetimeChoices', () => {
  const hours = (c: ReturnType<typeof linkLifetimeChoices>): number[] =>
    c.options.map((o) => o.hours);

  it('offers the presets up to the maximum, plus the default and maximum, and selects the default', () => {
    const c = linkLifetimeChoices(48, 240);
    expect(hours(c)).toEqual([24, 48, 168, 240]);
    expect(c.options.map((o) => o.label)).toEqual(['1 day', '2 days', '7 days', '10 days']);
    expect(c.selected).toBe(48);
  });

  it('never offers more than the maximum, labelling short lifetimes in hours', () => {
    const c = linkLifetimeChoices(1, 12);
    expect(hours(c)).toEqual([1, 12]);
    expect(c.options.map((o) => o.label)).toEqual(['1 hour', '12 hours']);
    expect(linkLifetimeChoices(168, 720)).toEqual({
      options: [
        { label: '1 day', hours: 24 },
        { label: '7 days', hours: 168 },
        { label: '30 days', hours: 720 },
      ],
      selected: 168,
    });
  });

  it('keeps the presets and the 7-day default when the hub does not say', () => {
    const cases: Array<[number | undefined, number | undefined]> = [
      [undefined, undefined],
      [24, undefined],
      [0, 720],
      [1.5, 720],
    ];
    for (const [d, m] of cases) {
      const c = linkLifetimeChoices(d, m);
      expect(hours(c)).toEqual([24, 168, 720]);
      expect(c.selected).toBe(168);
    }
  });
});

describe('formatBytes', () => {
  it('formats sizes', () => {
    expect(formatBytes(12)).toBe('12 B');
    expect(formatBytes(2048)).toBe('2.0 KiB');
    expect(formatBytes(3 * 1024 * 1024)).toBe('3.0 MiB');
  });
});

describe('isInlineType and baseName', () => {
  it('mirrors the hub inline list', () => {
    for (const mt of [
      'text/markdown',
      'text/plain',
      'text/tab-separated-values',
      'image/png',
      'APPLICATION/JSON',
    ]) {
      expect(isInlineType(mt)).toBe(true);
    }
    for (const mt of [
      'text/html',
      'image/svg+xml',
      'application/pdf',
      'application/octet-stream',
    ]) {
      expect(isInlineType(mt)).toBe(false);
    }
  });

  it('takes the last path segment', () => {
    expect(baseName('dir/sub/page.html')).toBe('page.html');
    expect(baseName('page.html')).toBe('page.html');
  });
});

describe('artifact page paths', () => {
  it('round-trips current and versioned paths', () => {
    expect(artifactPagePath({ id: 'a/b', scopeRef: 'p 1' })).toBe(
      '/projects/p%201/artifacts/a%2Fb'
    );
    expect(artifactPagePath({ id: 'a', scopeRef: 'p' }, 3)).toBe('/projects/p/artifacts/a/v/3');
    expect(parseArtifactPagePath('/projects/p%201/artifacts/a%2Fb')).toEqual({
      projectId: 'p 1',
      id: 'a/b',
      seq: 0,
    });
    expect(parseArtifactPagePath('/projects/p/artifacts/a/v/3?x=1')).toEqual({
      projectId: 'p',
      id: 'a',
      seq: 3,
    });
  });
  it('refuses other paths', () => {
    expect(parseArtifactPagePath('/projects/p/artifacts/a/v/0')).toBeNull();
    expect(parseArtifactPagePath('/projects/p/artifacts/a/v/x')).toBeNull();
    expect(parseArtifactPagePath('/projects/p/artifacts')).toBeNull();
    expect(parseArtifactPagePath('/projects/p/artifacts/%E0')).toBeNull();
  });
});

describe('sha256Hex', () => {
  it('hashes the bytes', async () => {
    expect(await sha256Hex(new Blob(['abc']))).toBe(
      'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad'
    );
  });
});

interface Call {
  url: string;
  method: string;
  headers: Record<string, string>;
  body: unknown;
}

function recordFetch(handler: (c: Call) => Response): Call[] {
  const calls: Call[] = [];
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const c: Call = {
        url: requestUrl(input),
        method: init?.method ?? 'GET',
        headers: (init?.headers as Record<string, string>) ?? {},
        body: init?.body,
      };
      calls.push(c);
      return Promise.resolve(handler(c));
    })
  );
  return calls;
}

const json = (v: unknown, status = 200): Response =>
  new Response(JSON.stringify(v), { status, headers: { 'Content-Type': 'application/json' } });

describe('publishFiles', () => {
  afterEach(() => vi.unstubAllGlobals());

  it('creates the version, uploads only what the hub asks for, then finalizes', async () => {
    const calls = recordFetch((c) => {
      if (c.method === 'POST' && c.url === '/api/v1/artifacts/a-1/versions') {
        return json(
          { artifact: { id: 'a-1' }, version: { seq: 4 }, upload: { required: ['docs/new.md'] } },
          201
        );
      }
      if (c.method === 'PUT') return new Response(null, { status: 204 });
      if (c.url.endsWith('/finalize'))
        return json({ artifact: { id: 'a-1' }, version: { seq: 4 } });
      return json({ error: { message: 'unexpected' } }, 500);
    });
    const progress: string[] = [];
    await publishFiles({
      artifactId: 'a-1',
      entry: 'docs/new.md',
      note: 'edit',
      files: [
        { path: 'docs/new.md', data: new Blob(['abc']) },
        { path: 'img/kept.png', size: 9, sha256: 'f'.repeat(64) },
      ],
      onProgress: (done, total, path) => progress.push(`${done}/${total} ${path}`),
    });
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      'POST /api/v1/artifacts/a-1/versions',
      'PUT /api/v1/artifacts/a-1/versions/4/files/docs/new.md',
      'POST /api/v1/artifacts/a-1/versions/4/finalize',
    ]);
    expect(JSON.parse(calls[0].body as string)).toEqual({
      entry: 'docs/new.md',
      note: 'edit',
      files: [
        {
          path: 'docs/new.md',
          size: 3,
          sha256: 'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad',
        },
        { path: 'img/kept.png', size: 9, sha256: 'f'.repeat(64) },
      ],
    });
    expect(calls[1].headers['X-Content-SHA256']).toBe(
      'ba7816bf8f01cfea414140de5dae2223b00361a396177a9cb410ff61f20015ad'
    );
    expect(progress).toEqual(['1/1 docs/new.md']);
  });

  it('sends title, key and scope only for a new artifact', async () => {
    const calls = recordFetch((c) => {
      if (c.method === 'POST' && c.url === '/api/v1/artifacts') {
        return json({ artifact: { id: 'n' }, version: { seq: 1 }, upload: { required: [] } }, 201);
      }
      return json({ artifact: { id: 'n' }, version: { seq: 1 } });
    });
    await publishFiles({
      scope: 'p-1',
      title: 'T',
      key: 'k',
      entry: 'a.md',
      files: [{ path: 'a.md', data: new Blob(['x']) }],
    });
    expect(JSON.parse(calls[0].body as string)).toMatchObject({
      scope: 'p-1',
      title: 'T',
      key: 'k',
    });
  });

  it('stops when the hub asks for a file it was not given the bytes of', async () => {
    recordFetch(() =>
      json({ artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: ['kept.png'] } }, 201)
    );
    await expect(
      publishFiles({
        artifactId: 'a',
        entry: 'a.md',
        files: [
          { path: 'a.md', data: new Blob(['x']) },
          { path: 'kept.png', size: 1, sha256: 'e'.repeat(64) },
        ],
      })
    ).rejects.toThrow('kept.png');
  });

  it('reports the hub error of a failed upload', async () => {
    recordFetch((c) => {
      if (c.method === 'PUT')
        return json({ error: { code: 'too_large', message: 'too big' } }, 413);
      return json(
        { artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: ['a.md'] } },
        201
      );
    });
    await expect(
      publishFiles({
        artifactId: 'a',
        entry: 'a.md',
        files: [{ path: 'a.md', data: new Blob(['x']) }],
      })
    ).rejects.toThrow(/a\.md: .*too big/);
  });
});

describe('publishFiles after a failure', () => {
  afterEach(() => vi.unstubAllGlobals());

  const files = (): { path: string; data: Blob }[] => [{ path: 'a.md', data: new Blob(['abc']) }];

  it('reports the pending version and resumes only the files not yet uploaded', async () => {
    let failB = true;
    const calls = recordFetch((c) => {
      if (c.method === 'POST' && c.url === '/api/v1/artifacts') {
        return json(
          { artifact: { id: 'n-1' }, version: { seq: 1 }, upload: { required: ['a.md', 'b.png'] } },
          201
        );
      }
      if (c.method === 'PUT') {
        return c.url.endsWith('/b.png') && failB
          ? json({ error: { code: 'internal', message: 'boom' } }, 500)
          : new Response(null, { status: 204 });
      }
      if (c.url.endsWith('/finalize'))
        return json({ artifact: { id: 'n-1' }, version: { seq: 1 } });
      return json({}, 500);
    });
    const two = (): { path: string; data: Blob }[] => [
      { path: 'a.md', data: new Blob(['abc']) },
      { path: 'b.png', data: new Blob(['png']) },
    ];
    const req = { scope: 'p-1', title: 'T', entry: 'a.md' };
    const failure = await publishFiles({ ...req, files: two() }).catch((e: unknown) => e);
    expect(failure).toBeInstanceOf(PublishError);
    const pending = (failure as PublishError).pending!;
    expect(pending).toMatchObject({ artifactId: 'n-1', seq: 1, required: ['b.png'] });
    expect(publishErrorMessage(failure)).toContain('continues where it stopped');
    expect(publishErrorMessage(failure)).toContain('removed after 24 hours');

    failB = false;
    const progress: string[] = [];
    await publishFiles({
      ...req,
      files: two(),
      resume: pending,
      onProgress: (done, total, path) => progress.push(`${done}/${total} ${path}`),
    });
    expect(calls.map((c) => `${c.method} ${c.url}`)).toEqual([
      'POST /api/v1/artifacts',
      'PUT /api/v1/artifacts/n-1/versions/1/files/a.md',
      'PUT /api/v1/artifacts/n-1/versions/1/files/b.png',
      'PUT /api/v1/artifacts/n-1/versions/1/files/b.png',
      'POST /api/v1/artifacts/n-1/versions/1/finalize',
    ]);
    expect(progress).toEqual(['1/1 b.png']);
  });

  it('uploads the files finalize reports missing on the next attempt', async () => {
    recordFetch((c) => {
      if (c.url.endsWith('/finalize')) {
        return json(
          {
            error: {
              code: 'incomplete',
              message: '1 file(s) of the manifest have not been uploaded',
              details: { missing: ['a.md'], missingCount: 1 },
            },
          },
          409
        );
      }
      if (c.method === 'PUT') return new Response(null, { status: 204 });
      return json(
        { artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: ['a.md'] } },
        201
      );
    });
    const err = await publishFiles({ artifactId: 'a', entry: 'a.md', files: files() }).catch(
      (e: unknown) => e
    );
    expect((err as PublishError).pending).toMatchObject({ seq: 2, required: ['a.md'] });
  });

  it('falls back to every file asked for at create when finalize lists only some missing', async () => {
    let finalizeCalls = 0;
    let failB = true;
    recordFetch((c) => {
      if (c.method === 'POST' && c.url === '/api/v1/artifacts') {
        return json(
          { artifact: { id: 'n' }, version: { seq: 1 }, upload: { required: ['a.md', 'b.png'] } },
          201
        );
      }
      if (c.method === 'PUT') {
        return c.url.endsWith('/b.png') && failB
          ? json({ error: { code: 'internal', message: 'boom' } }, 500)
          : new Response(null, { status: 204 });
      }
      finalizeCalls++;
      return json(
        {
          error: {
            code: 'incomplete',
            message: '2 file(s) of the manifest have not been uploaded',
            details: { missing: ['a.md'], missingCount: 2 },
          },
        },
        409
      );
    });
    const two = (): { path: string; data: Blob }[] => [
      { path: 'a.md', data: new Blob(['abc']) },
      { path: 'b.png', data: new Blob(['png']) },
    ];
    const first = await publishFiles({ scope: 'p', title: 'T', entry: 'a.md', files: two() }).catch(
      (e: unknown) => e
    );
    expect((first as PublishError).pending).toMatchObject({
      required: ['b.png'],
      all: ['a.md', 'b.png'],
    });
    failB = false;
    const second = await publishFiles({
      scope: 'p',
      title: 'T',
      entry: 'a.md',
      files: two(),
      resume: (first as PublishError).pending,
    }).catch((e: unknown) => e);
    expect(finalizeCalls).toBe(1);
    expect((second as PublishError).pending).toMatchObject({ required: ['a.md', 'b.png'] });
  });

  it('leaves out missing files it has no bytes for', async () => {
    recordFetch((c) => {
      if (c.url.endsWith('/finalize')) {
        return json(
          {
            error: {
              code: 'incomplete',
              message: 'missing',
              details: { missing: ['ghost.md', 'a.md'], missingCount: 2 },
            },
          },
          409
        );
      }
      if (c.method === 'PUT') return new Response(null, { status: 204 });
      return json(
        { artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: ['a.md'] } },
        201
      );
    });
    const err = await publishFiles({ artifactId: 'a', entry: 'a.md', files: files() }).catch(
      (e: unknown) => e
    );
    expect((err as PublishError).pending).toMatchObject({ required: ['a.md'] });
  });

  for (const status of [403, 404]) {
    it(`does not offer to resume after a ${status}`, async () => {
      recordFetch((c) => {
        if (c.method === 'PUT') return json({ error: { code: 'x', message: 'no' } }, status);
        return json(
          { artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: ['a.md'] } },
          201
        );
      });
      const err = await publishFiles({ artifactId: 'a', entry: 'a.md', files: files() }).catch(
        (e: unknown) => e
      );
      expect((err as PublishError).pending).toBeNull();
    });
  }

  it('starts a new version when the content changed since the failure', async () => {
    const calls = recordFetch((c) => {
      if (c.method === 'POST' && !c.url.endsWith('/finalize')) {
        return json({ artifact: { id: 'a' }, version: { seq: 3 }, upload: { required: [] } }, 201);
      }
      return json({ artifact: { id: 'a' }, version: { seq: 3 } });
    });
    await publishFiles({
      artifactId: 'a',
      entry: 'a.md',
      files: [{ path: 'a.md', data: new Blob(['changed']) }],
      resume: { artifactId: 'a', seq: 2, required: ['a.md'], all: ['a.md'], fingerprint: 'old' },
    });
    expect(calls[0].url).toBe('/api/v1/artifacts/a/versions');
    expect(calls[1].url).toBe('/api/v1/artifacts/a/versions/3/finalize');
  });

  it('does not offer to resume a version that is no longer pending', async () => {
    recordFetch((c) => {
      if (c.url.endsWith('/finalize')) {
        return json({ error: { code: 'conflict', message: 'the version is not pending' } }, 409);
      }
      return json({ artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: [] } }, 201);
    });
    const err = await publishFiles({ artifactId: 'a', entry: 'a.md', files: files() }).catch(
      (e: unknown) => e
    );
    expect((err as PublishError).pending).toBeNull();
    expect(publishErrorMessage(err)).not.toContain('24 hours');
  });

  it('keeps the version resumable when finalize finds files missing', async () => {
    recordFetch((c) => {
      if (c.url.endsWith('/finalize')) {
        return json({ error: { code: 'incomplete', message: '1 file(s) missing' } }, 409);
      }
      return json({ artifact: { id: 'a' }, version: { seq: 2 }, upload: { required: [] } }, 201);
    });
    const err = await publishFiles({ artifactId: 'a', entry: 'a.md', files: files() }).catch(
      (e: unknown) => e
    );
    expect((err as PublishError).pending).toMatchObject({ artifactId: 'a', seq: 2 });
  });
});

describe('listProjectArtifacts', () => {
  afterEach(() => vi.unstubAllGlobals());
  it("asks for the caller's artifacts homed in the project", async () => {
    const calls = recordFetch(() => json({ artifacts: [] }));
    await listProjectArtifacts('p 1', { q: 'rep', cursor: 'c1' });
    expect(calls[0].url).toBe('/api/v1/artifacts?mine=1&scope=p+1&q=rep&cursor=c1');
  });
});

describe('message artifact helpers', () => {
  const A = '5f1c2d3e-0000-4000-8000-0000000000aa';
  const B = '5f1c2d3e-0000-4000-8000-0000000000bb';
  const ref = (id: string): MessageArtifactRef => ({
    ref: `scion://artifact/${id}`,
    id,
    available: false,
  });

  it('formats references', () => {
    expect(formatArtifactRef(A)).toBe(`scion://artifact/${A}`);
    expect(formatArtifactRef(A, 0)).toBe(`scion://artifact/${A}`);
    expect(formatArtifactRef(A, 4)).toBe(`scion://artifact/${A}@4`);
  });

  it('orders refs by first appearance in the body, case-insensitively, others last in input order', () => {
    const body = `see scion://artifact/${B.toUpperCase()} and scion://artifact/${A}@2`;
    const c = { ...ref('5f1c2d3e-0000-4000-8000-0000000000cc') };
    const d = { ...ref('5f1c2d3e-0000-4000-8000-0000000000dd') };
    expect(orderArtifactRefs([c, ref(A), d, ref(B)], body).map((r) => r.id)).toEqual([
      B,
      A,
      c.id,
      d.id,
    ]);
  });
});

describe('artifactListUrl and artifactPagePath', () => {
  const A = '5f1c2d3e-0000-4000-8000-0000000000aa';

  it('builds the list URL with mine=1 and only the set filters', () => {
    expect(artifactListUrl({})).toBe('/api/v1/artifacts?mine=1');
    expect(artifactListUrl({ q: '  design ', ownedOnly: true }, 'c1')).toBe(
      '/api/v1/artifacts?mine=1&q=design&owner=me&cursor=c1'
    );
    expect(artifactListUrl({ q: 'design' }, 'c1', 25)).toBe(
      '/api/v1/artifacts?mine=1&q=design&cursor=c1&limit=25'
    );
  });

  it('drops a whitespace-only search', () => {
    expect(artifactListUrl({ q: '   ' })).toBe('/api/v1/artifacts?mine=1');
  });

  it('percent-encodes the page path', () => {
    expect(artifactPagePath({ id: A, scopeRef: 'proj 1' })).toBe(
      `/projects/proj%201/artifacts/${A}`
    );
  });
});

describe('sharing helpers', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  it('narrows to a project with the scope filter only when one is given', () => {
    expect(artifactListUrl({ scope: 'proj-1' }, 'c1')).toBe(
      '/api/v1/artifacts?mine=1&scope=proj-1&cursor=c1'
    );
    expect(artifactListUrl({ scope: '' })).toBe('/api/v1/artifacts?mine=1');
  });

  it('passes q= to a project list when filtering shared artifacts', async () => {
    const urls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        urls.push(requestUrl(input));
        return Promise.resolve(new Response('{"artifacts":[]}', { status: 200 }));
      })
    );
    await listProjectArtifacts('p-1', { q: 'is:shared' });
    expect(urls).toEqual(['/api/v1/artifacts?mine=1&scope=p-1&q=is%3Ashared']);
  });

  it('makes the hub-relative link absolute', () => {
    expect(shareLinkUrl('/api/v1/artifacts/shared/abc', 'https://hub.example.com')).toBe(
      'https://hub.example.com/api/v1/artifacts/shared/abc'
    );
  });

  it('prefers the hub shareUrl for a created link and falls back to the hub-relative url (ptone/scion#7107)', () => {
    const url = '/api/v1/artifacts/shared/abc';
    expect(
      createdLinkUrl(
        { url, shareUrl: 'https://links.example.net/api/v1/artifacts/shared/abc' },
        'https://hub.example.com'
      )
    ).toBe('https://links.example.net/api/v1/artifacts/shared/abc');
    expect(createdLinkUrl({ url }, 'https://hub.example.com')).toBe(
      'https://hub.example.com/api/v1/artifacts/shared/abc'
    );
    expect(createdLinkUrl({ url, shareUrl: '' }, 'https://hub.example.com')).toBe(
      'https://hub.example.com/api/v1/artifacts/shared/abc'
    );
  });

  it('prefers an http(s) content-host viewUrl for new-tab views and falls back to the hub-relative url', () => {
    const url = '/api/v1/artifacts/view/cap/index.html';
    const contentUrl = 'https://content.example.net/api/v1/artifacts/view/cap/index.html';
    expect(newTabViewUrl({ url, viewUrl: contentUrl })).toBe(contentUrl);
    expect(
      newTabViewUrl({ url, viewUrl: 'http://127.0.0.1:8080/api/v1/artifacts/view/cap/index.html' })
    ).toBe('http://127.0.0.1:8080/api/v1/artifacts/view/cap/index.html');
    expect(newTabViewUrl({ url })).toBe(url);
    expect(newTabViewUrl({ url, viewUrl: '' })).toBe(url);
    expect(newTabViewUrl(null)).toBe('');
    expect(newTabViewUrl(undefined)).toBe('');
    for (const bad of [
      'javascript:alert(1)',
      'JAVASCRIPT:alert(1)',
      'data:text/html,<script>alert(1)</script>',
      'blob:https://content.example.net/123',
      '//evil.example.net/api/v1/artifacts/view/cap/index.html',
      '/api/v1/artifacts/view/other/index.html',
      'http:evil.example.net',
      'https://',
      ' https://content.example.net/api/v1/artifacts/view/cap/index.html',
    ]) {
      expect(newTabViewUrl({ url, viewUrl: bad })).toBe(url);
    }
  });

  it('counts what an expiry cuts like the hub does', () => {
    const now = new Date('2026-10-08T12:00:00Z');
    const links: ShareLink[] = [
      { id: 'a', createdAt: '', expiresAt: '2026-10-15T12:00:00Z' },
      { id: 'b', createdAt: '', expiresAt: '2026-10-09T00:00:00Z' },
      { id: 'c', createdAt: '', expiresAt: '2026-10-01T00:00:00Z' },
    ];
    const grants = [{ id: 'g1' }, { id: 'g2' }] as ArtifactGrant[];
    expect(expiryImpact(new Date('2026-10-10T00:00:00Z'), links, grants, now)).toEqual({
      linksCutShort: 1,
      grantsRemoved: 2,
    });
    expect(expiryImpact(new Date('2026-10-08T18:00:00Z'), links, grants, now)).toEqual({
      linksCutShort: 2,
      grantsRemoved: 2,
    });
    expect(expiryImpact(null, links, grants, now)).toEqual({ linksCutShort: 0, grantsRemoved: 0 });
  });
});

describe('where the caller may publish (ptone/scion#5477)', () => {
  afterEach(() => {
    vi.unstubAllGlobals();
  });

  const choice = (id: string, name: string, slug = id): ProjectChoice => ({ id, name, slug });
  const json = (body: unknown, status = 200): Response =>
    new Response(JSON.stringify(body), {
      status,
      headers: { 'Content-Type': 'application/json' },
    });

  it('orders the global project first, then by name', () => {
    const sorted = sortProjectChoices([
      choice('w', 'Web'),
      choice('g', 'Global', 'global'),
      choice('a', 'Alpha'),
    ]);
    expect(sorted.map((p) => p.id)).toEqual(['g', 'a', 'w']);
  });

  it('preselects the global project, else the only choice, else nothing', () => {
    const global = choice('g', 'Global', 'global');
    expect(defaultProjectChoice([choice('a', 'A'), global])).toBe('g');
    expect(defaultProjectChoice([choice('a', 'A')])).toBe('a');
    expect(defaultProjectChoice([choice('a', 'A'), choice('b', 'B')])).toBe('');
    expect(defaultProjectChoice([])).toBe('');
  });

  it('keeps only the projects that pass the check, in order', async () => {
    const projects = ['a', 'b', 'c', 'd', 'e', 'f'].map((id) => choice(id, id));
    const allowed = new Set(['b', 'e', 'f']);
    const check = vi.fn((id: string) => Promise.resolve(allowed.has(id)));
    const out = await filterPublishable(projects, { check });
    expect(out.map((p) => p.id)).toEqual(['b', 'e', 'f']);
    expect(check).toHaveBeenCalledTimes(6);
  });

  it('with firstOnly, starts no new check after the first pass', async () => {
    const projects = Array.from({ length: 20 }, (_, i) => choice(`p${i}`, `p${i}`));
    // The first project (global, in real use) passes: its answer comes back
    // first, so no further check starts.
    const check = vi.fn((id: string) => Promise.resolve(id === 'p0' || id === 'p15'));
    const out = await filterPublishable(projects, { check, firstOnly: true });
    expect(out.map((p) => p.id)).toEqual(['p0']);
    // Only the first pool's worth of checks ran, not all twenty.
    expect(check).toHaveBeenCalledTimes(PUBLISH_CHECK_CONCURRENCY);
  });

  it('keeps at most PUBLISH_CHECK_CONCURRENCY checks in flight', async () => {
    const projects = Array.from({ length: 20 }, (_, i) => choice(`p${i}`, `p${i}`));
    let inFlight = 0;
    let peak = 0;
    const check = async (): Promise<boolean> => {
      inFlight++;
      peak = Math.max(peak, inFlight);
      await new Promise((r) => setTimeout(r, 0));
      inFlight--;
      return true;
    };
    const out = await filterPublishable(projects, { check });
    expect(out).toHaveLength(20);
    expect(peak).toBe(PUBLISH_CHECK_CONCURRENCY);
  });

  it('reports the publishable projects so far, in order, as checks pass', async () => {
    const projects = ['a', 'b', 'c'].map((id) => choice(id, id));
    // c answers first, then a; b is not publishable.
    const delays: Record<string, number> = { a: 5, b: 1, c: 0 };
    const check = (id: string): Promise<boolean> =>
      new Promise((r) => setTimeout(() => r(id !== 'b'), delays[id]));
    const updates: string[][] = [];
    const out = await filterPublishable(projects, {
      check,
      onUpdate: (sofar) => updates.push(sofar.map((p) => p.id)),
    });
    expect(updates).toEqual([['c'], ['a', 'c']]);
    expect(out.map((p) => p.id)).toEqual(['a', 'c']);
  });

  it('fails the whole filter when one check fails', async () => {
    const check = (id: string): Promise<boolean> =>
      id === 'b' ? Promise.reject(new Error('boom')) : Promise.resolve(true);
    await expect(
      filterPublishable([choice('a', 'a'), choice('b', 'b')], { check })
    ).rejects.toThrow('boom');
  });

  it('reads canCreate from a one-row list narrowed to the project', async () => {
    const urls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        urls.push(url);
        if (url.includes('scope=yes'))
          return Promise.resolve(json({ artifacts: [], canCreate: true }));
        if (url.includes('scope=no')) return Promise.resolve(json({ artifacts: [] }));
        if (url.includes('scope=hidden')) {
          return Promise.resolve(json({ error: { code: 'forbidden', message: 'no' } }, 403));
        }
        return Promise.resolve(json({ error: { code: 'internal', message: 'boom' } }, 500));
      })
    );
    expect(await canPublishIn('yes')).toBe(true);
    expect(await canPublishIn('no')).toBe(false);
    expect(await canPublishIn('hidden')).toBe(false);
    await expect(canPublishIn('broken')).rejects.toThrow();
    expect(urls[0]).toBe('/api/v1/artifacts?mine=1&scope=yes&limit=1');
  });

  it('lists the projects the caller can see across pages, global first, without mine', async () => {
    const urls: string[] = [];
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url = requestUrl(input);
        urls.push(url);
        if (url.includes('cursor=c1')) {
          return Promise.resolve(json({ projects: [{ id: 'g', name: 'Global', slug: 'global' }] }));
        }
        return Promise.resolve(
          json({
            projects: [
              { id: 'w', name: 'Web', slug: 'web' },
              { id: 'x', slug: 'x' },
            ],
            nextCursor: 'c1',
          })
        );
      })
    );
    const out = await listReadableProjects();
    expect(out).toEqual({
      projects: [
        { id: 'g', name: 'Global', slug: 'global' },
        { id: 'w', name: 'Web', slug: 'web' },
        { id: 'x', name: 'x', slug: 'x' },
      ],
      truncated: false,
    });
    expect(urls).toEqual(['/api/v1/projects?limit=200', '/api/v1/projects?limit=200&cursor=c1']);
    // mine=true means projects the caller owns: a member may publish too.
    for (const u of urls) expect(new URL(u, 'http://x').searchParams.has('mine')).toBe(false);
  });

  it('looks up the global project by slug, exactly', async () => {
    const urls: string[] = [];
    let answer: unknown = { projects: [{ id: 'g', name: 'Global', slug: 'global' }] };
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        urls.push(requestUrl(input));
        return Promise.resolve(json(answer));
      })
    );
    expect(await findGlobalProject()).toEqual({ id: 'g', name: 'Global', slug: 'global' });
    expect(urls).toEqual(['/api/v1/projects?slug=global&limit=1']);
    answer = { projects: [] };
    expect(await findGlobalProject()).toBeNull();
    // Only the exact slug counts.
    answer = { projects: [{ id: 'x', slug: 'global-1' }] };
    expect(await findGlobalProject()).toBeNull();
  });

  it('leaves the skipped project (global) out of the paged list', async () => {
    vi.stubGlobal(
      'fetch',
      vi.fn(() =>
        Promise.resolve(
          json({
            projects: [
              { id: 'g', name: 'Global', slug: 'global' },
              { id: 'w', name: 'Web', slug: 'web' },
            ],
          })
        )
      )
    );
    const out = await listReadableProjects({ skip: 'g' });
    expect(out.projects.map((p) => p.id)).toEqual(['w']);
  });

  it('stops checking and reports nothing more once aborted', async () => {
    const projects = Array.from({ length: 20 }, (_, i) => choice(`p${i}`, `p${i}`));
    const abort = new AbortController();
    const check = vi.fn(async (): Promise<boolean> => {
      await new Promise((r) => setTimeout(r, 0));
      return true;
    });
    const updates: number[] = [];
    const run = filterPublishable(projects, {
      check,
      signal: abort.signal,
      onUpdate: (sofar) => updates.push(sofar.length),
    });
    abort.abort();
    await expect(run).rejects.toThrow();
    // The first pool had started; nothing after the abort.
    expect(check).toHaveBeenCalledTimes(PUBLISH_CHECK_CONCURRENCY);
    expect(updates).toEqual([]);
  });

  it('stops at the cap and says the list was truncated', async () => {
    let n = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn(() => {
        n++;
        const projects = Array.from({ length: 200 }, (_, i) => ({
          id: `p${n}-${i}`,
          slug: `s${n}-${i}`,
        }));
        return Promise.resolve(json({ projects, nextCursor: `c${n}` }));
      })
    );
    const out = await listReadableProjects();
    expect(out.projects).toHaveLength(READABLE_PROJECTS_CAP);
    expect(out.truncated).toBe(true);
    expect(n).toBe(READABLE_PROJECTS_CAP / 200);
  });
});

describe('subscribeArtifactChanges', () => {
  it('connects with credentials, parses lifecycle events, clamps negative afterSeq, and stops on close', () => {
    const listeners = new Map<string, Array<(e: Event) => void>>();
    const closedUrls: string[] = [];
    let lastUrl = '';
    let lastInit: EventSourceInit | undefined;
    let errorHandler: (() => void) | null = null;

    class FakeEventSource {
      url: string;
      onerror: (() => void) | null = null;
      constructor(url: string, init?: EventSourceInit) {
        this.url = url;
        lastUrl = url;
        lastInit = init;
      }
      addEventListener(type: string, fn: (e: Event) => void): void {
        const list = listeners.get(type) ?? [];
        list.push(fn);
        listeners.set(type, list);
      }
      close(): void {
        closedUrls.push(this.url);
      }
      triggerError(): void {
        errorHandler = this.onerror;
        this.onerror?.();
      }
    }

    const instances: FakeEventSource[] = [];
    vi.stubGlobal(
      'EventSource',
      class extends FakeEventSource {
        constructor(url: string, init?: EventSourceInit) {
          super(url, init);
          instances.push(this);
        }
      }
    );

    const events: ArtifactChangeEvent[] = [];
    const errors: number[] = [];
    const sub = subscribeArtifactChanges(
      'art/123',
      -5,
      (ev) => events.push(ev),
      () => errors.push(1)
    );
    const instance = instances[0] ?? null;

    expect(lastUrl).toBe('/api/v1/artifacts/art%2F123/changes?afterSeq=0');
    expect(lastInit).toEqual({ withCredentials: true });

    const emit = (type: string, data: string): void => {
      for (const fn of listeners.get(type) ?? []) {
        fn(new MessageEvent(type, { data }));
      }
    };

    emit('init', JSON.stringify({ currentSeq: 3 }));
    emit('version', JSON.stringify({ currentSeq: 4 }));
    emit('version', '{not-json');
    emit('reconnect', JSON.stringify({ reason: 'max_age' }));
    emit('revoked', JSON.stringify({ reason: 'unauthorized' }));

    expect(events).toEqual([
      { type: 'init', currentSeq: 3, reason: undefined },
      { type: 'version', currentSeq: 4, reason: undefined },
      { type: 'reconnect', currentSeq: undefined, reason: 'max_age' },
      { type: 'revoked', currentSeq: undefined, reason: 'unauthorized' },
    ]);

    instance!.triggerError();
    expect(errorHandler).not.toBeNull();
    expect(errors).toHaveLength(1);

    sub.close();
    expect(closedUrls).toEqual(['/api/v1/artifacts/art%2F123/changes?afterSeq=0']);

    // Events and errors after close are ignored.
    emit('version', JSON.stringify({ currentSeq: 5 }));
    instance!.triggerError();
    expect(events).toHaveLength(4);
    expect(errors).toHaveLength(1);
  });
});
