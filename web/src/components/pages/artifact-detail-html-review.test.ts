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
 * Unit tests for HTML review visible feedback, expanded in-place layout,
 * review-aware Open in new tab, and fail-closed launch checks (ptone/scion#12091).
 */

import { afterEach, beforeAll, describe, expect, it, vi } from 'vitest';

import type { ArtifactResponse } from '../../client/artifacts.js';
import type { ScionPageArtifactDetail } from './artifact-detail.js';
import { resetPrincipalNames } from '../../client/principal-names.js';
import { requestUrl } from '../../client/__fixtures__/request-url.js';
import { ARTIFACTS_HTML_REVIEWS_FLAG, setFeatureFlag } from '../../utils/feature-flags.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../../utils/auth.js';

vi.mock('../../utils/toast.js', () => ({ showToast: vi.fn() }));

const ID = '4c1f0e8e-1c87-4d8a-9a2b-0f5f7f0b8b11';
const VIEW_CAP = 'cap-secret-token-12345';
const VIEW_URL = `/api/v1/artifacts/view/${VIEW_CAP}/index.html`;

function htmlArtifactMeta(seq = 2): ArtifactResponse {
  return {
    artifact: {
      id: ID,
      ref: `scion://artifact/${ID}`,
      scopeKind: 'project',
      scopeRef: 'proj-1',
      ownerKind: 'user',
      ownerRef: 'u-1',
      title: 'Quarterly Proposal',
      currentSeq: 3,
      createdAt: '2026-12-18T10:00:00Z',
      updatedAt: '2026-12-18T12:00:00Z',
    },
    version: {
      seq,
      ref: `scion://artifact/${ID}@${seq}`,
      kind: 'publish',
      entryPath: 'index.html',
      totalBytes: 2048,
      fileCount: 3,
      createdAt: '2026-12-18T12:00:00Z',
      state: 'ready',
      files: [
        { path: 'index.html', size: 1000, sha256: 'aa', mediaType: 'text/html' },
        { path: 'details.html', size: 800, sha256: 'bb', mediaType: 'text/html' },
        { path: 'remote.html', size: 100, sha256: 'dd', mediaType: 'text/html', origin: 'remote' },
        { path: 'data.json', size: 248, sha256: 'cc', mediaType: 'application/json' },
      ],
    },
    canPublish: true,
    canReview: true,
  };
}

function mockHtmlHub(
  opts: { seq?: number; versionStatus?: number; expiresInMs?: number; viewUrl?: string } = {}
): void {
  const seq = opts.seq ?? 2;
  const meta = htmlArtifactMeta(seq);
  const expiresAt = new Date(Date.now() + (opts.expiresInMs ?? 30 * 60 * 1000)).toISOString();

  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url = requestUrl(input);
      const method = init?.method ?? 'GET';
      if (method === 'POST' && url.includes('/view')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              url: VIEW_URL,
              ...(opts.viewUrl !== undefined ? { viewUrl: opts.viewUrl } : {}),
              expiresAt,
              remoteImages: false,
            }),
            {
              status: 200,
            }
          )
        );
      }
      if (url.includes('/html-discussion/pending')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              currentSeq: 3,
              items: [
                {
                  id: 'pend-1',
                  artifactId: ID,
                  startedSeq: seq,
                  viewedSeq: seq,
                  initialAnchor: {
                    kind: 'element',
                    file: 'index.html',
                    tag: 'pricing-annual',
                    label: 'Annual plan',
                  },
                  anchor: {
                    kind: 'element',
                    file: 'index.html',
                    tag: 'pricing-annual',
                    label: 'Annual plan',
                  },
                  body: 'Private secret draft text',
                  mentions: [],
                  createdAt: '2026-12-18T12:00:00Z',
                  updatedAt: '2026-12-18T12:00:00Z',
                  expiresAt: '2027-01-17T12:00:00Z',
                  matchStatus: 'attached',
                },
              ],
            }),
            { status: 200 }
          )
        );
      }
      if (url.includes('/html-discussion/presence')) {
        return Promise.resolve(new Response(JSON.stringify({ participants: [] }), { status: 200 }));
      }
      if (url.includes('/html-discussion')) {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              artifactId: ID,
              viewedSeq: seq,
              currentSeq: 3,
              revision: 1,
              allowedActions: { canComment: true, canSubmit: true, canClose: true },
              targets: [{ tag: 'pricing-annual', file: 'index.html', label: 'Annual plan' }],
              threads: [],
            }),
            { status: 200 }
          )
        );
      }
      if (url.endsWith('/versions') || url.includes('/versions?')) {
        return Promise.resolve(
          new Response(JSON.stringify({ versions: [meta.version], total: 1 }), { status: 200 })
        );
      }
      if (url.includes(`/versions/${seq}`)) {
        if (opts.versionStatus && opts.versionStatus !== 200) {
          return Promise.resolve(new Response('not found', { status: opts.versionStatus }));
        }
        return Promise.resolve(new Response(JSON.stringify(meta), { status: 200 }));
      }
      if (url.endsWith('/grants')) {
        return Promise.resolve(
          new Response(JSON.stringify({ grants: [], crossProjectSharing: false }), { status: 200 })
        );
      }
      return Promise.resolve(new Response(JSON.stringify(meta), { status: 200 }));
    })
  );
}

async function mountPage(
  path: string,
  readySelector = '.untrusted iframe'
): Promise<ScionPageArtifactDetail> {
  const el = document.createElement('scion-page-artifact-detail') as ScionPageArtifactDetail;
  el.pageData = { path } as unknown as ScionPageArtifactDetail['pageData'];
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot?.querySelector(readySelector)).not.toBeNull();
  });
  return el;
}

describe('ScionPageArtifactDetail HTML review (#12091)', () => {
  beforeAll(async () => {
    await import('./artifact-detail.js');
  });

  afterEach(() => {
    document.body.innerHTML = '';
    vi.restoreAllMocks();
    vi.useRealTimers();
    resetPrincipalNames();
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, false);
  });

  it('switches Open in new tab href between standalone and pinned expanded review route without leaking capability or drafts (INV-6)', async () => {
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    mockHtmlHub({ seq: 2 });

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);

    // Review OFF: Open in new tab points to standalone view URL with noopener noreferrer.
    const openLinkOff = el.shadowRoot!.querySelector('.html-open-new-tab') as HTMLElement;
    expect(openLinkOff).not.toBeNull();
    expect(openLinkOff.getAttribute('href')).toBe(VIEW_URL);
    expect(openLinkOff.getAttribute('rel')).toBe('noopener noreferrer');

    // Enter Review mode.
    const reviewToggle = el.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement;
    reviewToggle.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.html-expand-toggle')).not.toBeNull();
      expect(el.shadowRoot!.querySelector('.html-show-feedback-toggle')).not.toBeNull();
      expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });

    // Review ON: Open in new tab points to pinned /v/2?review=expanded with no capability or draft text.
    const openLinkOn = el.shadowRoot!.querySelector('.html-open-new-tab') as HTMLElement;
    const href = openLinkOn.getAttribute('href') ?? '';
    expect(href).toBe(`/projects/proj-1/artifacts/${ID}/v/2?review=expanded`);
    expect(href).not.toContain(VIEW_CAP);
    expect(href).not.toContain('/api/v1/artifacts/view/');
    expect(href).not.toContain('Private secret draft text');
    expect(openLinkOn.getAttribute('rel')).toBe('noopener noreferrer');

    // Show feedback toggle starts pressed=true and toggles without closing Review.
    const showBtn = el.shadowRoot!.querySelector('.html-show-feedback-toggle') as HTMLButtonElement;
    expect(showBtn.getAttribute('aria-pressed')).toBe('true');
    showBtn.click();
    await el.updateComplete;
    expect(showBtn.getAttribute('aria-pressed')).toBe('false');
    expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
  });

  it('uses content-host viewUrl when Review is OFF while keeping ?review=expanded and the iframe on the Hub origin', async () => {
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    const contentViewUrl = `https://content.example.net${VIEW_URL}`;
    mockHtmlHub({ seq: 2, viewUrl: contentViewUrl });

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);

    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframe.getAttribute('src')).toBe(VIEW_URL);

    // Review OFF: ordinary HTML opens on content-host viewUrl.
    const openLinkOff = el.shadowRoot!.querySelector('.html-open-new-tab') as HTMLElement;
    expect(openLinkOff.getAttribute('href')).toBe(contentViewUrl);

    // Enter Review mode: ?review=expanded stays on the Hub origin.
    (el.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });
    const openLinkOn = el.shadowRoot!.querySelector('.html-open-new-tab') as HTMLElement;
    expect(openLinkOn.getAttribute('href')).toBe(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded`
    );
    expect(iframe.getAttribute('src')).toBe(VIEW_URL);
  });

  it('expands in place without replacing the iframe element and exits on Escape while keeping Review active (INV-10)', async () => {
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    mockHtmlHub({ seq: 2 });

    const immersiveEvents: boolean[] = [];
    document.body.addEventListener('scion-immersive-mode', ((
      e: CustomEvent<{ active: boolean }>
    ) => {
      immersiveEvents.push(e.detail.active);
    }) as EventListener);

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const iframeBefore = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframeBefore).not.toBeNull();

    (el.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.html-expand-toggle')).not.toBeNull();
    });

    (el.shadowRoot!.querySelector('.html-expand-toggle') as HTMLElement).click();
    await el.updateComplete;

    expect(el.hasAttribute('html-review-expanded')).toBe(true);
    expect(immersiveEvents).toEqual([true]);
    expect(el.shadowRoot!.querySelector('.html-expanded-toolbar')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.html-expanded-sandbox')?.textContent).toContain(
      'Sandboxed'
    );

    // Same iframe DOM node is preserved (never reloaded).
    const iframeExpanded = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframeExpanded).toBe(iframeBefore);
    expect(iframeExpanded.getAttribute('sandbox')).toBe('allow-scripts');
    expect(iframeExpanded.getAttribute('referrerpolicy')).toBe('no-referrer');

    // Escape exits expanded view without ending Review.
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;

    expect(el.hasAttribute('html-review-expanded')).toBe(false);
    expect(immersiveEvents).toEqual([true, false]);
    expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.untrusted iframe')).toBe(iframeBefore);
  });

  it('fails closed on invalid file query params, disabled flag, and revoked version (INV-8, INV-9)', async () => {
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    mockHtmlHub({ seq: 2 });

    // Path traversal rejected.
    const elTraversal = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded&file=../etc/passwd`,
      '[data-html-review-launch-error]'
    );
    expect(elTraversal.shadowRoot!.querySelector('[data-html-review-launch-error]')).not.toBeNull();
    expect(elTraversal.shadowRoot!.querySelector('scion-html-review-panel')).toBeNull();
    elTraversal.remove();

    // Non-HTML file rejected.
    const elJson = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded&file=data.json`,
      '[data-html-review-launch-error]'
    );
    expect(elJson.shadowRoot!.querySelector('[data-html-review-launch-error]')).not.toBeNull();
    expect(elJson.shadowRoot!.querySelector('scion-html-review-panel')).toBeNull();
    elJson.remove();

    // Missing HTML file rejected.
    const elMissing = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded&file=missing.html`,
      '[data-html-review-launch-error]'
    );
    expect(elMissing.shadowRoot!.querySelector('[data-html-review-launch-error]')).not.toBeNull();
    expect(elMissing.shadowRoot!.querySelector('scion-html-review-panel')).toBeNull();
    elMissing.remove();

    // Disabled experiment flag rejected.
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, false);
    const elDisabled = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded`,
      '[data-html-review-launch-error]'
    );
    expect(elDisabled.shadowRoot!.querySelector('[data-html-review-launch-error]')).not.toBeNull();
    expect(elDisabled.shadowRoot!.querySelector('scion-html-review-panel')).toBeNull();
    elDisabled.remove();

    // Valid non-entry HTML file succeeds and derives iframe src from validated file.path.
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    const elValid = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded&file=details.html`
    );
    await vi.waitFor(() => {
      expect(elValid.hasAttribute('html-review-expanded')).toBe(true);
    });
    const iframe = elValid.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframe.getAttribute('src')).toBe(`/api/v1/artifacts/view/${VIEW_CAP}/details.html`);
    elValid.remove();

    // Revoked/404 pinned version shows 404 without falling back to latest.
    mockHtmlHub({ seq: 2, versionStatus: 404 });
    const elRevoked = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded`,
      'scion-page-404'
    );
    expect(elRevoked.shadowRoot!.querySelector('scion-page-404')).not.toBeNull();
    expect(elRevoked.shadowRoot!.querySelector('scion-html-review-panel')).toBeNull();
  });

  it('clears expanded mode and overlays on ACCOUNT_TEARDOWN_EVENT (INV-4, INV-14)', async () => {
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    mockHtmlHub({ seq: 2 });

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2?review=expanded`);
    await vi.waitFor(() => {
      expect(el.hasAttribute('html-review-expanded')).toBe(true);
      expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });

    window.dispatchEvent(new CustomEvent(ACCOUNT_TEARDOWN_EVENT));
    await el.updateComplete;

    expect(el.hasAttribute('html-review-expanded')).toBe(false);
    expect(el.shadowRoot!.querySelector('scion-html-review-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('.html-highlight-layer')).toBeNull();
  });

  it('clears persistent overlays, destroys the bridge, and prevents stale marks on re-mint when the view expires', async () => {
    vi.useFakeTimers({ toFake: ['setTimeout', 'clearTimeout', 'Date'] });
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    mockHtmlHub({ seq: 2, expiresInMs: 5000 });

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframe).not.toBeNull();

    let helperPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;
    const parentMsgs: Array<Record<string, unknown>> = [];

    Object.defineProperty(iframe, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({
        x: 0,
        y: 0,
        left: 0,
        top: 0,
        right: 800,
        bottom: 600,
        width: 800,
        height: 600,
        toJSON: () => ({}),
      }),
    });
    Object.defineProperty(iframe, 'contentWindow', {
      configurable: true,
      value: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstrapMsg = msg;
          helperPort = (transfer?.[0] as MessagePort) ?? null;
          if (helperPort) {
            helperPort.onmessage = (ev: MessageEvent) => {
              if (ev.data && typeof ev.data === 'object') {
                parentMsgs.push(ev.data as Record<string, unknown>);
              }
            };
            helperPort.start();
          }
        },
      },
    });

    // Enter Review mode and push a visibleLayout snapshot so a real bubble & mark render.
    (el.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(helperPort).not.toBeNull();
      expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });

    const env = {
      protocol: 'scion.review.v1',
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
    };
    helperPort!.postMessage({
      ...env,
      type: 'ready',
      file: 'index.html',
      capabilities: ['element-tag', 'visible-layout'],
    });
    helperPort!.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: [{ tag: 'pricing-annual', rect: { x: 20, y: 40, width: 240, height: 100 } }],
      blocks: [],
      ambiguousTags: [],
    });

    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('.html-comment-bubble[data-bubble-id="tag:pricing-annual"]')
      ).not.toBeNull();
      expect(el.shadowRoot!.querySelector('.html-mark-box')).not.toBeNull();
    });

    // Advance past view expiry.
    await vi.advanceTimersByTimeAsync(5500);
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.notice.expired')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.html-comment-bubble')).toBeNull();
    expect(el.shadowRoot!.querySelector('.html-highlight-layer')).toBeNull();

    // Bridge destroy() must have sent disable and detached the port.
    await vi.waitFor(() => {
      expect(parentMsgs.some((m) => m.type === 'disable')).toBe(true);
    });
    const countAfterExpiry = parentMsgs.length;

    // Late layout message on the expired port must be ignored.
    helperPort!.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: [{ tag: 'pricing-annual', rect: { x: 20, y: 40, width: 240, height: 100 } }],
      blocks: [],
      ambiguousTags: [],
    });
    await el.updateComplete;

    // Re-mint the view via "Reload view": viewExpired clears, and no stale marks reappear.
    (el.shadowRoot!.querySelector('.notice.expired sl-button') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.notice.expired')).toBeNull();
    });
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.html-comment-bubble')).toBeNull();
    expect(el.shadowRoot!.querySelector('.html-mark-box')).toBeNull();
    expect(parentMsgs.slice(countAfterExpiry).some((m) => m.type === 'requestVisibleLayout')).toBe(
      false
    );

    helperPort?.close();
  });

  it('excludes remote text/html files from bridge allowedFiles', async () => {
    setFeatureFlag(ARTIFACTS_HTML_REVIEWS_FLAG, true);
    mockHtmlHub({ seq: 2 });

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;

    let helperPort: MessagePort | null = null;
    let bootstrapMsg: Record<string, unknown> | null = null;
    Object.defineProperty(iframe, 'getBoundingClientRect', {
      configurable: true,
      value: () => ({
        x: 0,
        y: 0,
        left: 0,
        top: 0,
        right: 800,
        bottom: 600,
        width: 800,
        height: 600,
        toJSON: () => ({}),
      }),
    });
    Object.defineProperty(iframe, 'contentWindow', {
      configurable: true,
      value: {
        postMessage(
          msg: Record<string, unknown>,
          _targetOrigin: string,
          transfer?: Transferable[]
        ) {
          bootstrapMsg = msg;
          helperPort = (transfer?.[0] as MessagePort) ?? null;
          helperPort?.start();
        },
      },
    });

    (el.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(helperPort).not.toBeNull();
      expect(el.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });

    const env = {
      protocol: 'scion.review.v1',
      mountId: bootstrapMsg!.mountId,
      generation: bootstrapMsg!.generation,
    };

    // Remote HTML file must be rejected by bridge.setAllowedFiles.
    helperPort!.postMessage({
      ...env,
      type: 'ready',
      file: 'remote.html',
      capabilities: ['element-tag', 'visible-layout'],
    });
    helperPort!.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'remote.html',
      tags: [{ tag: 'pricing-annual', rect: { x: 20, y: 40, width: 240, height: 100 } }],
      blocks: [],
      ambiguousTags: [],
    });
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.html-comment-bubble')).toBeNull();

    // Local HTML file is accepted and renders the bubble.
    helperPort!.postMessage({
      ...env,
      type: 'ready',
      file: 'index.html',
      capabilities: ['element-tag', 'visible-layout'],
    });
    helperPort!.postMessage({
      ...env,
      type: 'visibleLayout',
      file: 'index.html',
      tags: [{ tag: 'pricing-annual', rect: { x: 20, y: 40, width: 240, height: 100 } }],
      blocks: [],
      ambiguousTags: [],
    });
    await vi.waitFor(() => {
      expect(
        el.shadowRoot!.querySelector('.html-comment-bubble[data-bubble-id="tag:pricing-annual"]')
      ).not.toBeNull();
    });

    // Hovering a pending item shows emphasized-hover; selecting it without an
    // intervening mouseleave clears hover and transitions cleanly to emphasized-selected.
    const panel = el.shadowRoot!.querySelector('scion-html-review-panel')!;
    panel.dispatchEvent(
      new CustomEvent('html-review-hover', {
        detail: { threadId: null, pendingId: 'pend-1' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.html-mark-box.emphasized-hover')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.html-mark-box.emphasized-selected')).toBeNull();

    panel.dispatchEvent(
      new CustomEvent('html-review-select', {
        detail: { threadId: null, pendingId: 'pend-1' },
        bubbles: true,
        composed: true,
      })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.html-mark-box.emphasized-selected')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.html-mark-box.emphasized-hover')).toBeNull();

    // An over-limit rejected visibleLayout clears all prior clickable bubbles and marks
    // so no stale hit targets remain over scrolled or updated content.
    const warnSpy = vi.spyOn(console, 'warn').mockImplementation(() => {});
    try {
      helperPort!.postMessage({
        ...env,
        type: 'visibleLayout',
        file: 'index.html',
        tags: [],
        blocks: [
          {
            elementPath: [1, 0],
            rect: { x: 0, y: 0, width: 100, height: 20 },
            text: 'x'.repeat(50000),
          },
        ],
        ambiguousTags: [],
      });
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('.html-comment-bubble')).toBeNull();
        expect(el.shadowRoot!.querySelector('.html-mark-box')).toBeNull();
        expect(warnSpy).toHaveBeenCalledTimes(1);
      });
    } finally {
      warnSpy.mockRestore();
    }

    helperPort?.close();
  });

  it('layers hover tint over an opaque surface on .html-floating-add-btn:hover', () => {
    const DetailCtor = customElements.get('scion-page-artifact-detail') as unknown as {
      styles: { cssText?: string } | Array<{ cssText?: string }>;
    };
    const styles = Array.isArray(DetailCtor.styles) ? DetailCtor.styles : [DetailCtor.styles];
    const cssText = styles.map((s) => s.cssText ?? '').join('\n');

    const hoverMatch = cssText.match(/\.html-floating-add-btn:hover\s*\{([^}]*)\}/);
    expect(hoverMatch).not.toBeNull();
    const hoverBody = hoverMatch![1];

    // Must not replace the opaque surface with a bare translucent --scion-primary-tint.
    expect(hoverBody).not.toMatch(/\bbackground\s*:\s*var\(--scion-primary-tint\)/);
    expect(hoverBody).not.toMatch(/\bbackground-color\s*:\s*var\(--scion-primary-tint\)/);
    // Must keep an opaque surface and layer the tint over it.
    expect(hoverBody).toMatch(/\bbackground-color\s*:\s*var\(--scion-surface\)/);
    expect(hoverBody).toMatch(
      /\bbackground-image\s*:\s*linear-gradient\(\s*var\(--scion-primary-tint\)\s*,\s*var\(--scion-primary-tint\)\s*\)/
    );

    // Focus ring remains intact.
    expect(cssText).toMatch(
      /\.html-floating-add-btn:focus-visible\s*\{[^}]*outline:\s*2px solid var\(--scion-primary\)/
    );
  });
});
