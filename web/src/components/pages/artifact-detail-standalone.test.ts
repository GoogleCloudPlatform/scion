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
 * Tests for standalone PWA artifact viewing on <scion-page-artifact-detail>
 * (ptone/scion#11723).
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';

import type { ArtifactResponse } from '../../client/artifacts.js';
import { STANDALONE_DISPLAY_QUERY } from '../../client/viewport.js';
import type { ScionPageArtifactDetail } from './artifact-detail.js';

const ID = 'a-11723';
const VIEW_URL = 'https://view.example.test/api/v1/artifacts/view/cap-1/index.html';

function artifact(
  entryPath: string,
  mediaType: string,
  extraFiles: Array<{ path: string; mediaType: string }> = []
): ArtifactResponse {
  const files = [
    { path: entryPath, size: 42, sha256: 'abc', mediaType },
    ...extraFiles.map((f) => ({ path: f.path, size: 12, sha256: 'def', mediaType: f.mediaType })),
  ];
  return {
    artifact: {
      id: ID,
      ref: `scion://artifact/${ID}`,
      scopeKind: 'project',
      scopeRef: 'p-1',
      ownerKind: 'user',
      ownerRef: 'u-1',
      title: 'Standalone Test Artifact',
      currentSeq: 1,
      createdAt: '2026-04-01T00:00:00Z',
      updatedAt: '2026-04-01T00:00:00Z',
    },
    version: {
      seq: 1,
      ref: `scion://artifact/${ID}@1`,
      kind: 'publish',
      entryPath,
      totalBytes: 42,
      fileCount: files.length,
      createdAt: '2026-04-01T00:00:00Z',
      state: 'ready',
      files,
    },
  };
}

function mockFetch(meta: ArtifactResponse, rawBody = '# Hello standalone'): void {
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const method = init?.method ?? 'GET';
      if (url.endsWith('/versions')) {
        return Promise.resolve(new Response(JSON.stringify({ versions: [] }), { status: 200 }));
      }
      if (url.includes('/files/')) {
        return Promise.resolve(new Response(rawBody, { status: 200 }));
      }
      if (url.endsWith('/view') && method === 'POST') {
        return Promise.resolve(
          new Response(JSON.stringify({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' }), {
            status: 200,
          })
        );
      }
      if (url.includes('/api/v1/artifacts/')) {
        return Promise.resolve(new Response(JSON.stringify(meta), { status: 200 }));
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    })
  );
}

function setStandaloneMatchMedia(standalone: boolean): void {
  vi.stubGlobal(
    'matchMedia',
    vi.fn((query: string) => ({
      matches: standalone && query === STANDALONE_DISPLAY_QUERY,
      media: query,
      addEventListener: vi.fn(),
      removeEventListener: vi.fn(),
    }))
  );
}

async function mount(path = `/projects/p-1/artifacts/${ID}`): Promise<ScionPageArtifactDetail> {
  window.__SCION_FEATURES__ = {
    'hub.artifacts': true,
    'hub.artifacts_open_review_check': false,
    'hub.artifacts_review_drafts': false,
    'web.artifact_manage_access': false,
  };
  window.history.replaceState({}, '', path);
  const el = document.createElement('scion-page-artifact-detail') as ScionPageArtifactDetail;
  el.pageData = { path } as ScionPageArtifactDetail['pageData'];
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot!.querySelector('.entry-bar')).not.toBeNull();
  });
  await el.updateComplete;
  return el;
}

describe('scion-page-artifact-detail standalone PWA mode (ptone/scion#11723)', () => {
  beforeAll(async () => {
    const hd = (
      window as unknown as { happyDOM?: { settings: { disableIframePageLoading: boolean } } }
    ).happyDOM;
    if (hd) hd.settings.disableIframePageLoading = true;
    await import('./artifact-detail.js');
  });

  beforeEach(() => {
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    vi.unstubAllGlobals();
    delete (navigator as Navigator & { standalone?: boolean }).standalone;
    window.history.replaceState({}, '', '/');
  });

  it('keeps target="_blank" links unchanged in normal browser mode', async () => {
    setStandaloneMatchMedia(false);
    mockFetch(
      artifact('index.html', 'text/html', [{ path: 'notes.md', mediaType: 'text/markdown' }])
    );
    const el = await mount();

    const openTab = Array.from(el.shadowRoot!.querySelectorAll('.entry-bar sl-button')).find((b) =>
      b.textContent!.includes('Open in new tab')
    );
    expect(openTab).toBeDefined();
    expect(openTab!.getAttribute('href')).toBe(VIEW_URL);
    expect(openTab!.getAttribute('target')).toBe('_blank');

    const rawFileBtn = el.shadowRoot!.querySelector('sl-icon-button[label="Open raw notes.md"]');
    expect(rawFileBtn?.getAttribute('target')).toBe('_blank');
    expect(rawFileBtn?.getAttribute('href')).toContain('/files/notes.md');
  });

  it('in display-mode: standalone, opens HTML artifact in-app with Back to Scion instead of target="_blank"', async () => {
    setStandaloneMatchMedia(true);
    mockFetch(artifact('index.html', 'text/html'));
    const el = await mount();

    const buttons = Array.from(el.shadowRoot!.querySelectorAll('.entry-bar sl-button'));
    expect(buttons.some((b) => b.getAttribute('target') === '_blank')).toBe(false);

    const openBtn = el.shadowRoot!.querySelector('.standalone-open-view') as HTMLElement;
    expect(openBtn).not.toBeNull();
    expect(openBtn.hasAttribute('href')).toBe(false);
    expect(openBtn.hasAttribute('target')).toBe(false);

    openBtn.click();

    const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
    await vi.waitFor(() => {
      expect(viewer.shadowRoot).not.toBeNull();
      expect(viewer.shadowRoot!.querySelector('.untrusted iframe')).not.toBeNull();
    });
    const frame = viewer.shadowRoot!.querySelector('.untrusted iframe')!;
    expect(frame.getAttribute('src')).toBe(VIEW_URL);
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts');

    const backBtn = viewer.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement;
    expect(backBtn.textContent).toContain('Back to Scion');
    backBtn.click();
    await vi.waitFor(() => {
      expect(viewer.shadowRoot?.querySelector('.standalone-shell')).toBeNull();
    });
  });

  it('in iOS navigator.standalone mode, opens raw entry and Files-tab raw files in-app with Back to Scion', async () => {
    setStandaloneMatchMedia(false);
    Object.defineProperty(navigator, 'standalone', { value: true, configurable: true });
    mockFetch(
      artifact('design.md', 'text/markdown', [
        { path: 'data.json', mediaType: 'application/json' },
      ]),
      '{"ok":true}'
    );
    const el = await mount();

    const rawEntryBtn = el.shadowRoot!.querySelector('.standalone-open-raw') as HTMLElement;
    expect(rawEntryBtn).not.toBeNull();
    expect(rawEntryBtn.hasAttribute('href')).toBe(false);
    expect(rawEntryBtn.hasAttribute('target')).toBe(false);

    rawEntryBtn.click();
    await el.updateComplete;

    const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
    await vi.waitFor(() => {
      expect(viewer.shadowRoot!.querySelector('.raw-text')?.textContent).toContain('{"ok":true}');
    });

    (viewer.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement).click();
    await el.updateComplete;
    await (viewer as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(viewer.shadowRoot!.querySelector('.standalone-shell')).toBeNull();

    // Files tab "Open raw" icon button also opens in-app without target="_blank".
    const fileRawBtn = el.shadowRoot!.querySelector(
      'sl-icon-button.standalone-open-raw-file[label="Open raw data.json"]'
    ) as HTMLElement;
    expect(fileRawBtn).not.toBeNull();
    expect(fileRawBtn.hasAttribute('href')).toBe(false);
    expect(fileRawBtn.hasAttribute('target')).toBe(false);

    fileRawBtn.click();
    await el.updateComplete;
    await vi.waitFor(() => {
      expect(viewer.shadowRoot!.querySelector('.standalone-title')?.textContent).toBe('data.json');
    });
  });

  it('auto-opens full-screen artifact view with Back to Scion when reached via ?fullscreen=1 in standalone mode', async () => {
    setStandaloneMatchMedia(true);
    mockFetch(artifact('index.html', 'text/html'));
    const el = await mount(`/projects/p-1/artifacts/${ID}?fullscreen=1`);

    const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
    await vi.waitFor(() => {
      expect(viewer.shadowRoot!.querySelector('.standalone-shell')).not.toBeNull();
    });
    expect(viewer.shadowRoot!.querySelector('.back-to-scion-btn')?.textContent).toContain(
      'Back to Scion'
    );

    (viewer.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement).click();
    await el.updateComplete;
    await (viewer as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(viewer.shadowRoot!.querySelector('.standalone-shell')).toBeNull();
    expect(window.location.search).toBe('');
  });

  it('does not re-open standalone viewer on reload after closing a ?fullscreen=1 view', async () => {
    setStandaloneMatchMedia(true);
    let viewCalls = 0;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const method = init?.method ?? 'GET';
        if (url.endsWith('/versions')) {
          return Promise.resolve(new Response(JSON.stringify({ versions: [] }), { status: 200 }));
        }
        if (url.endsWith('/view') && method === 'POST') {
          viewCalls++;
          return Promise.resolve(
            new Response(
              JSON.stringify({
                url: `${VIEW_URL}?n=${viewCalls}`,
                expiresAt: '2099-01-01T00:00:00Z',
              }),
              { status: 200 }
            )
          );
        }
        if (url.includes('/api/v1/artifacts/')) {
          return Promise.resolve(
            new Response(JSON.stringify(artifact('index.html', 'text/html')), { status: 200 })
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      })
    );

    const el = await mount(`/projects/p-1/artifacts/${ID}?fullscreen=1`);
    const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
    await vi.waitFor(() => {
      expect(viewer.shadowRoot).not.toBeNull();
      expect(viewer.shadowRoot!.querySelector('.standalone-shell')).not.toBeNull();
    });

    (viewer.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(viewer.shadowRoot?.querySelector('.standalone-shell')).toBeNull();
    });
    expect(window.location.search).toBe('');
    // pageData.path still retains the initial ?fullscreen=1 passed by the router.
    expect(el.pageData?.path).toContain('?fullscreen=1');

    // Triggering a subsequent loadView via Refresh must NOT re-open the standalone viewer.
    (el.shadowRoot!.querySelector('.header-actions sl-button.refresh') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(viewCalls).toBeGreaterThanOrEqual(2);
    });
    await el.updateComplete;
    await (viewer as unknown as { updateComplete: Promise<boolean> }).updateComplete;
    expect(viewer.shadowRoot!.querySelector('.standalone-shell')).toBeNull();
  });

  it('mounts ArtifactAppController in standalone PWA mode when ARTIFACTS_APPS_FLAG is enabled and passes app context to standalone view', async () => {
    setStandaloneMatchMedia(true);
    let appLoadCalls = 0;
    const appMeta = artifact('index.html', 'text/html', [
      { path: 'scion-app.json', mediaType: 'application/json' },
    ]);
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const method = init?.method ?? 'GET';
        if (url.endsWith('/versions')) {
          return Promise.resolve(new Response(JSON.stringify({ versions: [] }), { status: 200 }));
        }
        if (url.endsWith('/view') && method === 'POST') {
          return Promise.resolve(
            new Response(JSON.stringify({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' }), {
              status: 200,
            })
          );
        }
        if (url.endsWith('/app/load') && method === 'POST') {
          appLoadCalls++;
          return Promise.resolve(
            new Response(
              JSON.stringify({
                seq: 1,
                ownerDisplayName: 'Todo Agent',
                digest: 'sha256-todo',
                actions: [
                  {
                    name: 'add_task',
                    label: 'Add task',
                    mode: 'typed',
                    input: { title: { kind: 'string', maxLength: 120 } },
                    output: { ok: { kind: 'boolean' } },
                  },
                ],
                enabled: true,
                binding: 'signed-binding-token',
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        if (url.includes('/api/v1/artifacts/')) {
          return Promise.resolve(new Response(JSON.stringify(appMeta), { status: 200 }));
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      })
    );

    window.__SCION_FEATURES__ = {
      'hub.artifacts': true,
      'hub.artifacts_apps': true,
      'hub.artifacts_open_review_check': false,
      'hub.artifacts_review_drafts': false,
      'web.artifact_manage_access': false,
    };
    const path = `/projects/p-1/artifacts/${ID}`;
    window.history.replaceState({}, '', path);
    const el = document.createElement('scion-page-artifact-detail') as ScionPageArtifactDetail;
    el.pageData = { path, user: { id: 'u-1' } } as ScionPageArtifactDetail['pageData'];
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.untrusted iframe')).not.toBeNull();
    });
    await el.updateComplete;

    // isAppBundleCandidate must return true in standaloneMode when ARTIFACTS_APPS_FLAG is enabled.
    const isCandidate = (
      el as unknown as { isAppBundleCandidate(v: ArtifactResponse['version']): boolean }
    ).isAppBundleCandidate(appMeta.version);
    expect(isCandidate).toBe(true);

    // Firing load on the Preview tab iframe must mount ArtifactAppController and call POST /app/load.
    const previewIframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(previewIframe.getAttribute('sandbox')).toBe('allow-scripts');
    const previewPostMessage = vi.fn();
    Object.defineProperty(previewIframe, 'contentWindow', {
      value: { postMessage: previewPostMessage },
      configurable: true,
    });
    previewIframe.dispatchEvent(new Event('load'));
    await vi.waitFor(() => {
      expect(previewPostMessage).toHaveBeenCalled();
      expect(appLoadCalls).toBe(1);
    });
    await vi.waitFor(() => {
      const toggle = el.shadowRoot!.querySelector('.app-mode-toggle');
      expect(toggle).not.toBeNull();
      expect(toggle!.textContent).toContain('Use · App');
    });

    // Clicking "Open in full view" must pass app context into <scion-artifact-standalone-view>
    // and mount ArtifactAppController when the standalone iframe loads.
    const openBtn = el.shadowRoot!.querySelector('.standalone-open-view') as HTMLElement;
    openBtn.click();
    const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
    await vi.waitFor(() => {
      expect(viewer.shadowRoot?.querySelector('.untrusted iframe')).not.toBeNull();
    });
    const standaloneIframe = viewer.shadowRoot!.querySelector(
      '.untrusted iframe'
    ) as HTMLIFrameElement;
    expect(standaloneIframe.getAttribute('sandbox')).toBe('allow-scripts');
    const standalonePostMessage = vi.fn();
    Object.defineProperty(standaloneIframe, 'contentWindow', {
      value: { postMessage: standalonePostMessage },
      configurable: true,
    });
    standaloneIframe.dispatchEvent(new Event('load'));
    await vi.waitFor(() => {
      expect(standalonePostMessage).toHaveBeenCalled();
      expect(appLoadCalls).toBe(2);
    });
    await vi.waitFor(() => {
      expect(viewer.shadowRoot!.querySelector('.app-mode-toggle')?.textContent).toContain(
        'Use · App'
      );
    });
  });

  it('keeps isAppBundleCandidate false in standalone PWA mode when ARTIFACTS_APPS_FLAG is off', async () => {
    setStandaloneMatchMedia(true);
    let appLoadCalls = 0;
    const appMeta = artifact('index.html', 'text/html', [
      { path: 'scion-app.json', mediaType: 'application/json' },
    ]);
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const method = init?.method ?? 'GET';
        if (url.endsWith('/versions')) {
          return Promise.resolve(new Response(JSON.stringify({ versions: [] }), { status: 200 }));
        }
        if (url.endsWith('/view') && method === 'POST') {
          return Promise.resolve(
            new Response(JSON.stringify({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' }), {
              status: 200,
            })
          );
        }
        if (url.endsWith('/app/load')) {
          appLoadCalls++;
        }
        if (url.includes('/api/v1/artifacts/')) {
          return Promise.resolve(new Response(JSON.stringify(appMeta), { status: 200 }));
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      })
    );

    window.__SCION_FEATURES__ = {
      'hub.artifacts': true,
      'hub.artifacts_apps': false,
      'hub.artifacts_open_review_check': false,
      'hub.artifacts_review_drafts': false,
      'web.artifact_manage_access': false,
    };
    const path = `/projects/p-1/artifacts/${ID}`;
    window.history.replaceState({}, '', path);
    const el = document.createElement('scion-page-artifact-detail') as ScionPageArtifactDetail;
    el.pageData = { path } as ScionPageArtifactDetail['pageData'];
    document.body.appendChild(el);
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.untrusted iframe')).not.toBeNull();
    });
    await el.updateComplete;

    const isCandidate = (
      el as unknown as { isAppBundleCandidate(v: ArtifactResponse['version']): boolean }
    ).isAppBundleCandidate(appMeta.version);
    expect(isCandidate).toBe(false);

    const previewIframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    previewIframe.dispatchEvent(new Event('load'));
    await new Promise((r) => setTimeout(r, 30));
    expect(appLoadCalls).toBe(0);
    expect(el.shadowRoot!.querySelector('.app-mode-toggle')).toBeNull();
  });
});
