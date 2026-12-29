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
 * Tests for interactive artifact app expanded host-shell (?app=expanded)
 * and host-container fullscreen (ptone/scion#12746).
 */

import { afterEach, beforeAll, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ArtifactResponse } from '../../client/artifacts.js';
import {
  ARTIFACTS_APPS_FLAG,
  ARTIFACTS_FLAG,
  ARTIFACTS_HTML_REVIEWS_FLAG,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import { ACCOUNT_TEARDOWN_EVENT } from '../../utils/auth.js';
import type { ScionPageArtifactDetail } from './artifact-detail.js';

const ID = 'art-app-shell-1';
const VIEW_CAP = 'cap-secret-app-token-98765';
const VIEW_URL = `/api/v1/artifacts/view/${VIEW_CAP}/index.html`;

function makeArtifactResponse(opts: {
  seq?: number;
  isApp?: boolean;
  extraFiles?: Array<{ path: string; mediaType: string }>;
}): ArtifactResponse {
  const seq = opts.seq ?? 2;
  const files = [
    { path: 'index.html', size: 256, sha256: 'a'.repeat(64), mediaType: 'text/html' },
    { path: 'details.html', size: 128, sha256: 'b'.repeat(64), mediaType: 'text/html' },
    { path: 'data.json', size: 64, sha256: 'c'.repeat(64), mediaType: 'application/json' },
    ...(opts.isApp !== false
      ? [
          {
            path: 'scion-app.json',
            size: 312,
            sha256: 'd'.repeat(64),
            mediaType: 'application/json',
          },
        ]
      : []),
    ...(opts.extraFiles ?? []).map((f) => ({
      path: f.path,
      size: 64,
      sha256: 'e'.repeat(64),
      mediaType: f.mediaType,
    })),
  ];
  return {
    artifact: {
      id: ID,
      ref: `scion://artifact/${ID}`,
      scopeKind: 'project',
      scopeRef: 'proj-1',
      ownerKind: 'agent',
      ownerRef: 'agent-todo',
      title: 'Interactive Todo App',
      currentSeq: seq,
      createdAt: '2026-04-01T00:00:00Z',
      updatedAt: '2026-04-01T00:00:00Z',
    },
    version: {
      seq,
      ref: `scion://artifact/${ID}@${seq}`,
      kind: 'publish',
      entryPath: 'index.html',
      totalBytes: 760,
      fileCount: files.length,
      createdAt: '2026-04-01T00:00:00Z',
      state: 'ready',
      files,
    },
    canPublish: true,
    canReview: true,
  };
}

function mockAppHub(
  opts: {
    seq?: number;
    isApp?: boolean;
    versionStatus?: number;
    viewUrl?: string;
    stateScope?: 'shared' | 'viewer' | '';
    onAppLoad?: () => void;
    onAppRequest?: () => Response | Promise<Response>;
    onAppWait?: () => Response | Promise<Response>;
  } = {}
): void {
  const seq = opts.seq ?? 2;
  const meta = makeArtifactResponse({ seq, isApp: opts.isApp });
  vi.stubGlobal(
    'fetch',
    vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      const method = (init?.method ?? 'GET').toUpperCase();
      if (
        opts.versionStatus === 404 &&
        url.includes(`/api/v1/artifacts/${ID}/versions/${seq}`) &&
        method === 'GET'
      ) {
        return Promise.resolve(
          new Response(JSON.stringify({ error: { message: 'not found' } }), { status: 404 })
        );
      }
      if (url.endsWith('/versions')) {
        return Promise.resolve(
          new Response(JSON.stringify({ versions: [meta.version] }), { status: 200 })
        );
      }
      if (url.endsWith('/view') && method === 'POST') {
        return Promise.resolve(
          new Response(
            JSON.stringify({
              url: VIEW_URL,
              ...(opts.viewUrl !== undefined ? { viewUrl: opts.viewUrl } : {}),
              expiresAt: new Date(Date.now() + 300_000).toISOString(),
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.endsWith('/app/load') && method === 'POST') {
        opts.onAppLoad?.();
        return Promise.resolve(
          new Response(
            JSON.stringify({
              seq,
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
              ...(opts.stateScope
                ? { stateScope: opts.stateScope, state: { board: '---------' }, stateRevision: 1 }
                : {}),
            }),
            { status: 200, headers: { 'Content-Type': 'application/json' } }
          )
        );
      }
      if (url.endsWith('/app/requests') && method === 'POST' && opts.onAppRequest) {
        return Promise.resolve(opts.onAppRequest());
      }
      if (url.includes('/app/requests/') && url.includes('/wait') && opts.onAppWait) {
        return Promise.resolve(opts.onAppWait());
      }
      if (url.includes(`/api/v1/artifacts/${ID}/review-threads`) && method === 'GET') {
        return Promise.resolve(new Response(JSON.stringify({ threads: [] }), { status: 200 }));
      }
      if (url.includes('/api/v1/artifacts/')) {
        return Promise.resolve(
          new Response(JSON.stringify(meta), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    })
  );
}

async function mountPage(
  path: string,
  waitForSelector = '.untrusted iframe'
): Promise<ScionPageArtifactDetail> {
  window.history.replaceState({}, '', path);
  const el = document.createElement('scion-page-artifact-detail') as ScionPageArtifactDetail;
  el.pageData = { path, user: { id: 'viewer-1' } } as ScionPageArtifactDetail['pageData'];
  document.body.appendChild(el);
  await vi.waitFor(() => {
    expect(el.shadowRoot!.querySelector(waitForSelector)).not.toBeNull();
  });
  await el.updateComplete;
  return el;
}

interface BootstrappedAppPort {
  port: MessagePort;
  mountId: string;
  generation: number;
  propose(correlationId: string, action: string, input: Record<string, unknown>): void;
}

/**
 * Triggers iframe load and captures the MessagePort transferred in the
 * scion.app.v1:bootstrap postMessage so tests can drive real bridge messages.
 */
async function bootstrapAppIframe(iframe: HTMLIFrameElement): Promise<BootstrappedAppPort> {
  let transferredPort: MessagePort | null = null;
  let mountId = '';
  let generation = 1;
  const postMessage = vi.fn(
    (
      msg: { type?: string; mountId?: string; generation?: number },
      _targetOrigin: string,
      transfer?: Transferable[]
    ) => {
      if (msg?.type === 'scion.app.v1:bootstrap' && transfer && transfer[0]) {
        transferredPort = transfer[0] as MessagePort;
        mountId = msg.mountId ?? '';
        generation = msg.generation ?? 1;
      }
    }
  );
  Object.defineProperty(iframe, 'contentWindow', {
    value: { postMessage },
    configurable: true,
  });
  iframe.dispatchEvent(new Event('load'));
  await vi.waitFor(() => {
    expect(transferredPort).not.toBeNull();
  });
  const port = transferredPort!;
  port.start();
  port.postMessage({
    protocol: 'scion.app.v1',
    mountId,
    generation,
    type: 'ready',
    correlationId: 'frame:ready',
    payload: { channels: ['app'], file: 'index.html' },
  });
  return {
    port,
    mountId,
    generation,
    propose(correlationId: string, action: string, input: Record<string, unknown>): void {
      port.postMessage({
        protocol: 'scion.app.v1',
        mountId,
        generation,
        type: 'propose',
        correlationId,
        payload: { action, input },
      });
    },
  };
}

describe('ScionPageArtifactDetail interactive app shell & fullscreen (ptone/scion#12746)', () => {
  beforeAll(async () => {
    const hd = (
      window as unknown as { happyDOM?: { settings: { disableIframePageLoading: boolean } } }
    ).happyDOM;
    if (hd) hd.settings.disableIframePageLoading = true;
    await import('./artifact-detail.js');
  });

  beforeEach(() => {
    window.__SCION_FEATURES__ = {
      [ARTIFACTS_FLAG]: true,
      [ARTIFACTS_APPS_FLAG]: true,
      [ARTIFACTS_HTML_REVIEWS_FLAG]: true,
      'hub.artifacts_open_review_check': false,
      'hub.artifacts_review_drafts': false,
      'web.artifact_manage_access': false,
    };
  });

  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    vi.unstubAllGlobals();
    window.history.replaceState({}, '', '/');
  });

  it('links Open in new tab to pinned ?app=expanded for interactive apps and keeps raw view URL for non-app HTML', async () => {
    mockAppHub({ seq: 2, isApp: true });
    const appEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const appLink = appEl.shadowRoot!.querySelector('.html-open-new-tab') as HTMLElement;
    expect(appLink).not.toBeNull();
    expect(appLink.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${ID}/v/2?app=expanded`);
    expect(appLink.getAttribute('href')).not.toContain(VIEW_CAP);
    expect(appLink.getAttribute('href')).not.toContain('/api/v1/artifacts/view/');
    expect(appLink.getAttribute('target')).toBe('_blank');

    // When HTML review is turned on for an app, review=expanded still takes precedence.
    (appEl.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(appEl.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });
    expect(appEl.shadowRoot!.querySelector('.html-open-new-tab')?.getAttribute('href')).toBe(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded`
    );
    appEl.remove();

    // Non-app HTML artifact keeps the raw view URL unchanged.
    mockAppHub({ seq: 2, isApp: false });
    const plainEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    expect(plainEl.shadowRoot!.querySelector('.html-open-new-tab')?.getAttribute('href')).toBe(
      VIEW_URL
    );
    plainEl.remove();

    // App bundle with ARTIFACTS_APPS_FLAG disabled also keeps the raw view URL.
    setFeatureFlag(ARTIFACTS_APPS_FLAG, false);
    mockAppHub({ seq: 2, isApp: true });
    const disabledEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    expect(disabledEl.shadowRoot!.querySelector('.html-open-new-tab')?.getAttribute('href')).toBe(
      VIEW_URL
    );
  });

  it('keeps ?app=expanded and ?review=expanded on the Hub origin even when viewUrl is returned, while non-app HTML uses viewUrl', async () => {
    const contentViewUrl = `https://content.example.net${VIEW_URL}`;
    mockAppHub({ seq: 2, isApp: true, viewUrl: contentViewUrl });
    const appEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    expect(appEl.shadowRoot!.querySelector('.html-open-new-tab')?.getAttribute('href')).toBe(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded`
    );
    expect(appEl.shadowRoot!.querySelector('.untrusted iframe')?.getAttribute('src')).toBe(
      VIEW_URL
    );

    (appEl.shadowRoot!.querySelector('.html-review-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(appEl.shadowRoot!.querySelector('scion-html-review-panel')).not.toBeNull();
    });
    expect(appEl.shadowRoot!.querySelector('.html-open-new-tab')?.getAttribute('href')).toBe(
      `/projects/proj-1/artifacts/${ID}/v/2?review=expanded`
    );
    appEl.remove();

    mockAppHub({ seq: 2, isApp: false, viewUrl: contentViewUrl });
    const plainEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    expect(plainEl.shadowRoot!.querySelector('.html-open-new-tab')?.getAttribute('href')).toBe(
      contentViewUrl
    );
    expect(plainEl.shadowRoot!.querySelector('.untrusted iframe')?.getAttribute('src')).toBe(
      VIEW_URL
    );
  });

  it('opens ?app=expanded in immersive host shell with working bridge, confirm dialog, panel, and Escape/exit', async () => {
    let appLoadCalls = 0;
    mockAppHub({ seq: 2, isApp: true, onAppLoad: () => appLoadCalls++ });

    const immersiveEvents: boolean[] = [];
    const onImmersive = (e: Event): void => {
      immersiveEvents.push(Boolean((e as CustomEvent<{ active: boolean }>).detail?.active));
    };
    document.body.addEventListener('scion-immersive-mode', onImmersive);

    try {
      const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2?app=expanded`);
      await vi.waitFor(() => {
        expect(el.hasAttribute('app-expanded')).toBe(true);
      });
      expect(immersiveEvents).toEqual([true]);
      expect(el.shadowRoot!.querySelector('.app-expanded-toolbar')).not.toBeNull();
      expect(el.shadowRoot!.querySelector('.html-expanded-sandbox')?.textContent).toContain(
        'Sandboxed'
      );

      const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
      expect(iframe.getAttribute('sandbox')).toBe('allow-scripts');
      expect(iframe.getAttribute('referrerpolicy')).toBe('no-referrer');

      const app = await bootstrapAppIframe(iframe);
      expect(appLoadCalls).toBe(1);

      await vi.waitFor(() => {
        const toggle = el.shadowRoot!.querySelector('.app-mode-toggle');
        expect(toggle).not.toBeNull();
        expect(toggle!.textContent).toContain('App panel');
        expect(toggle!.getAttribute('aria-expanded')).toBe('true');
      });

      // Open the trusted app panel from the expanded toolbar.
      (el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLElement).click();
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('scion-app-panel')).not.toBeNull();
      });

      // Propose an action from the iframe over the MessagePort — trusted confirm dialog renders.
      app.propose('req-expanded-1', 'add_task', { title: 'Buy milk' });
      await vi.waitFor(() => {
        const dialog = el.shadowRoot!.querySelector('scion-app-confirm-dialog');
        expect(dialog).not.toBeNull();
        expect(dialog!.shadowRoot?.textContent).toContain('Add task');
        expect(dialog!.shadowRoot?.textContent).toContain('Buy milk');
      });

      // Escape while confirm dialog is pending must NOT exit app-expanded mode.
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
      await el.updateComplete;
      expect(el.hasAttribute('app-expanded')).toBe(true);

      // Cancel the proposal so panel-close and expanded-exit Escape paths can be verified.
      const cancelBtn = el
        .shadowRoot!.querySelector('scion-app-confirm-dialog')!
        .shadowRoot!.querySelector('[data-confirm-cancel]') as HTMLElement;
      cancelBtn.click();
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).toBeNull();
      });

      // Escape while panel is open closes the panel without exiting app-expanded.
      window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
      });
      expect(el.hasAttribute('app-expanded')).toBe(true);

      // Clicking "Exit expanded view" exits immersive mode and keeps the same iframe intact.
      (el.shadowRoot!.querySelector('.app-exit-expanded') as HTMLElement).click();
      await el.updateComplete;
      expect(el.hasAttribute('app-expanded')).toBe(false);
      expect(immersiveEvents).toEqual([true, false]);
      expect(el.shadowRoot!.querySelector('.untrusted iframe')).toBe(iframe);
      app.port.close();
    } finally {
      document.body.removeEventListener('scion-immersive-mode', onImmersive);
    }
  });

  it('fails closed on ?app=expanded with disabled flag, non-app artifact, invalid file params, or 404 version', async () => {
    // 1. Disabled ARTIFACTS_APPS_FLAG
    setFeatureFlag(ARTIFACTS_APPS_FLAG, false);
    mockAppHub({ seq: 2, isApp: true });
    const elDisabled = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded`,
      '[data-app-launch-error]'
    );
    expect(elDisabled.hasAttribute('app-expanded')).toBe(false);
    expect(elDisabled.shadowRoot!.querySelector('.untrusted iframe')).toBeNull();
    elDisabled.remove();

    // 2. Non-app HTML artifact
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    mockAppHub({ seq: 2, isApp: false });
    const elNonApp = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded`,
      '[data-app-launch-error]'
    );
    expect(elNonApp.hasAttribute('app-expanded')).toBe(false);
    elNonApp.remove();

    // 3. Path traversal file param
    mockAppHub({ seq: 2, isApp: true });
    const elTraversal = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded&file=../etc/passwd`,
      '[data-app-launch-error]'
    );
    expect(elTraversal.hasAttribute('app-expanded')).toBe(false);
    elTraversal.remove();

    // 4. Non-HTML file param
    const elJson = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded&file=data.json`,
      '[data-app-launch-error]'
    );
    expect(elJson.hasAttribute('app-expanded')).toBe(false);
    elJson.remove();

    // 5. Missing HTML file param
    const elMissing = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded&file=missing.html`,
      '[data-app-launch-error]'
    );
    expect(elMissing.hasAttribute('app-expanded')).toBe(false);
    elMissing.remove();

    // 6. Valid non-entry HTML file succeeds with validated path
    const elValid = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded&file=details.html`
    );
    await vi.waitFor(() => {
      expect(elValid.hasAttribute('app-expanded')).toBe(true);
    });
    const iframe = elValid.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframe.getAttribute('src')).toBe(`/api/v1/artifacts/view/${VIEW_CAP}/details.html`);
    elValid.remove();

    // 7. Revoked/404 pinned version renders 404
    mockAppHub({ seq: 2, isApp: true, versionStatus: 404 });
    const el404 = await mountPage(
      `/projects/proj-1/artifacts/${ID}/v/2?app=expanded`,
      'scion-page-404'
    );
    expect(el404.hasAttribute('app-expanded')).toBe(false);
  });

  it('fullscreens the host workspace container (with trusted confirm dialog & panel) for apps, and only .untrusted for non-app HTML', async () => {
    // Interactive app: fullscreen targets .html-review-workspace (host container).
    mockAppHub({ seq: 2, isApp: true });
    const appEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const workspace = appEl.shadowRoot!.querySelector('.html-review-workspace') as HTMLElement;
    const untrusted = appEl.shadowRoot!.querySelector('.untrusted') as HTMLElement;
    const workspaceReqFs = vi.fn().mockResolvedValue(undefined);
    const untrustedReqFs = vi.fn().mockResolvedValue(undefined);
    workspace.requestFullscreen = workspaceReqFs;
    untrusted.requestFullscreen = untrustedReqFs;

    const iframe = appEl.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    const app = await bootstrapAppIframe(iframe);
    await vi.waitFor(() => {
      expect(appEl.shadowRoot!.querySelector('.app-mode-toggle')).not.toBeNull();
    });

    const fsBtn = appEl.shadowRoot!.querySelector('.html-fullscreen-btn') as HTMLElement;
    fsBtn.click();
    expect(workspaceReqFs).toHaveBeenCalledTimes(1);
    expect(untrustedReqFs).not.toHaveBeenCalled();

    // Simulate entering fullscreen on workspace: button flips to Exit full screen.
    Object.defineProperty(appEl.shadowRoot!, 'fullscreenElement', {
      value: workspace,
      configurable: true,
    });
    document.dispatchEvent(new Event('fullscreenchange'));
    await appEl.updateComplete;
    expect(appEl.shadowRoot!.querySelector('.html-fullscreen-btn')?.textContent).toContain(
      'Exit full screen'
    );

    // Open app panel and trigger confirm dialog: BOTH are descendants of the fullscreened workspace!
    (appEl.shadowRoot!.querySelector('.app-mode-toggle') as HTMLElement).click();
    app.propose('req-fs-1', 'add_task', { title: 'Fullscreen task' });
    await vi.waitFor(() => {
      const panel = workspace.querySelector('scion-app-panel');
      const dialog = workspace.querySelector('scion-app-confirm-dialog');
      expect(panel).not.toBeNull();
      expect(dialog).not.toBeNull();
      expect(workspace.contains(panel)).toBe(true);
      expect(workspace.contains(dialog)).toBe(true);
      expect(untrusted.contains(panel)).toBe(false);
      expect(untrusted.contains(dialog)).toBe(false);
    });

    // Clicking Exit full screen calls document.exitFullscreen().
    const exitFs = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(document, 'exitFullscreen', {
      value: exitFs,
      configurable: true,
    });
    (appEl.shadowRoot!.querySelector('.html-fullscreen-btn') as HTMLElement).click();
    expect(exitFs).toHaveBeenCalledTimes(1);

    Object.defineProperty(appEl.shadowRoot!, 'fullscreenElement', {
      value: null,
      configurable: true,
    });
    document.dispatchEvent(new Event('fullscreenchange'));
    app.port.close();
    appEl.remove();

    // Non-app HTML artifact: fullscreen STILL targets .untrusted only.
    mockAppHub({ seq: 2, isApp: false });
    const plainEl = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const plainWorkspace = plainEl.shadowRoot!.querySelector(
      '.html-review-workspace'
    ) as HTMLElement;
    const plainUntrusted = plainEl.shadowRoot!.querySelector('.untrusted') as HTMLElement;
    const plainWorkspaceReqFs = vi.fn().mockResolvedValue(undefined);
    const plainUntrustedReqFs = vi.fn().mockResolvedValue(undefined);
    plainWorkspace.requestFullscreen = plainWorkspaceReqFs;
    plainUntrusted.requestFullscreen = plainUntrustedReqFs;

    (plainEl.shadowRoot!.querySelector('.html-fullscreen-btn') as HTMLElement).click();
    expect(plainUntrustedReqFs).toHaveBeenCalledTimes(1);
    expect(plainWorkspaceReqFs).not.toHaveBeenCalled();
  });

  it('clears app-expanded, immersive mode, and app chrome on ACCOUNT_TEARDOWN_EVENT and disconnect', async () => {
    mockAppHub({ seq: 2, isApp: true });
    const immersiveEvents: boolean[] = [];
    const onImmersive = (e: Event): void => {
      immersiveEvents.push(Boolean((e as CustomEvent<{ active: boolean }>).detail?.active));
    };
    document.body.addEventListener('scion-immersive-mode', onImmersive);

    try {
      const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2?app=expanded`);
      await vi.waitFor(() => {
        expect(el.hasAttribute('app-expanded')).toBe(true);
      });
      const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
      const app = await bootstrapAppIframe(iframe);
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('.app-mode-toggle')).not.toBeNull();
      });
      (el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLElement).click();
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('scion-app-panel')).not.toBeNull();
      });

      window.dispatchEvent(new CustomEvent(ACCOUNT_TEARDOWN_EVENT));
      await el.updateComplete;
      expect(el.hasAttribute('app-expanded')).toBe(false);
      expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
      expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).toBeNull();
      expect(immersiveEvents).toEqual([true, false]);
      app.port.close();
      el.remove();

      // Also verify disconnect from active app-expanded cleans up cleanly.
      const el2 = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2?app=expanded`);
      await vi.waitFor(() => {
        expect(el2.hasAttribute('app-expanded')).toBe(true);
      });
      el2.remove();
      expect(el2.hasAttribute('app-expanded')).toBe(false);
    } finally {
      document.body.removeEventListener('scion-immersive-mode', onImmersive);
    }
  });

  it('keeps Confirm: Off toolbar button visible when panel is closed, shows compact progress/completion without opening panel, and restores On on toolbar tap', async () => {
    window.sessionStorage.clear();
    let resolveWait: ((res: Response) => void) | null = null;
    let requestCalls = 0;
    mockAppHub({
      seq: 2,
      isApp: true,
      stateScope: 'shared',
      onAppRequest: () => {
        requestCalls += 1;
        return new Response(
          JSON.stringify({
            id: `req-${requestCalls}`,
            seq: 2,
            state: 'queued',
            revision: 1,
            deadline: new Date(Date.now() + 60_000).toISOString(),
          }),
          { status: 202, headers: { 'Content-Type': 'application/json' } }
        );
      },
      onAppWait: () =>
        new Promise<Response>((resolve) => {
          resolveWait = resolve;
        }),
    });

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    const app = await bootstrapAppIframe(iframe);

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.app-mode-toggle')).not.toBeNull();
    });
    // Stateful app starts collapsed with no Confirm: Off toolbar button.
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).toBeNull();

    // Open panel and toggle Confirm: On -> Confirm: Off.
    (el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-panel')).not.toBeNull();
    });
    const panel = el.shadowRoot!.querySelector('scion-app-panel') as HTMLElement;
    const confirmToggle = panel.shadowRoot!.querySelector(
      '[data-app-autoconfirm-toggle]'
    ) as HTMLButtonElement;
    expect(confirmToggle.textContent).toContain('Confirm: On');
    confirmToggle.click();

    await vi.waitFor(() => {
      const toolbarBtn = el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]');
      expect(toolbarBtn).not.toBeNull();
      expect(toolbarBtn!.textContent).toContain('Confirm: Off');
      expect(toolbarBtn!.textContent).not.toMatch(/auto-confirm/i);
    });

    // Close the app panel -> Confirm: Off toolbar button remains visible.
    (panel.shadowRoot!.querySelector('[data-app-panel-close]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    });
    expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).not.toBeNull();

    // Play a move while closed -> no dialog, panel stays closed, compact progress visible.
    app.propose('move-1', 'add_task', { title: 'B2' });
    await vi.waitFor(() => {
      expect(requestCalls).toBe(1);
      const compact = el.shadowRoot!.querySelector('[data-app-compact-status]');
      expect(compact).not.toBeNull();
      expect(compact!.getAttribute('data-status-kind')).toBe('progress');
      expect(compact!.textContent).toContain('Add task…');
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).toBeNull();

    // Complete move -> compact feedback transitions to Done and panel stays closed.
    resolveWait!(
      new Response(
        JSON.stringify({
          id: 'req-1',
          seq: 2,
          action: 'add_task',
          state: 'completed',
          revision: 2,
          result: { ok: true },
        }),
        { status: 200, headers: { 'Content-Type': 'application/json' } }
      )
    );
    await vi.waitFor(() => {
      const compact = el.shadowRoot!.querySelector('[data-app-compact-status]');
      expect(compact?.getAttribute('data-status-kind')).toBe('success');
      expect(compact?.textContent).toContain('Add task · Done');
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();

    // Reopening panel still shows Confirm: Off.
    (el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLElement).click();
    await vi.waitFor(() => {
      const reopened = el.shadowRoot!.querySelector('scion-app-panel') as HTMLElement | null;
      expect(reopened).not.toBeNull();
      expect(
        reopened!.shadowRoot!.querySelector('[data-app-autoconfirm-toggle]')?.textContent
      ).toContain('Confirm: Off');
    });

    // Close panel again, then tap Confirm: Off in toolbar -> restores On WITHOUT opening panel.
    (
      el
        .shadowRoot!.querySelector('scion-app-panel')!
        .shadowRoot!.querySelector('[data-app-panel-close]') as HTMLElement
    ).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    });
    (el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]') as HTMLElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).toBeNull();
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();

    // Next proposal now requires confirmation dialog again.
    app.propose('move-2', 'add_task', { title: 'C3' });
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).not.toBeNull();
    });
    expect(requestCalls).toBe(1);

    app.port.close();
  });

  it('keeps toolbar Confirm: Off and compact status wrappable and truncatable for narrow/mobile viewports', () => {
    const DetailCtor = customElements.get('scion-page-artifact-detail') as {
      styles: Array<{ cssText: string }>;
    };
    const cssText = DetailCtor.styles.map((s) => s.cssText).join('\n');
    expect(cssText).toContain('.app-toolbar-controls');
    expect(cssText).toContain('flex-wrap: wrap');
    expect(cssText).toContain('.app-confirm-off-btn');
    expect(cssText).toContain('.app-reconnect-btn');
    expect(cssText).toContain('.app-compact-status-text');
    expect(cssText).toContain('text-overflow: ellipsis');
  });

  it('exposes closed-panel toolbar Reconnect button when session expires and recovers without auto-resubmit', async () => {
    window.sessionStorage.clear();
    let loadCalls = 0;
    let loadShouldFail = false;
    let requestCalls = 0;
    mockAppHub({
      seq: 2,
      isApp: true,
      stateScope: 'shared',
      onAppLoad: () => {
        loadCalls += 1;
      },
      onAppRequest: () => {
        requestCalls += 1;
        return new Response('{}', { status: 500 });
      },
    });
    const baseFetch = globalThis.fetch;
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        const method = (init?.method ?? 'GET').toUpperCase();
        if (url.endsWith('/app/load') && method === 'POST' && loadShouldFail) {
          loadCalls += 1;
          return Promise.reject(new TypeError('offline'));
        }
        return baseFetch(input, init);
      })
    );

    const el = await mountPage(`/projects/proj-1/artifacts/${ID}/v/2`);
    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    const app = await bootstrapAppIframe(iframe);

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.app-mode-toggle')).not.toBeNull();
    });
    // Panel stays closed for stateful app.
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-app-toolbar-reconnect]')).toBeNull();

    // Simulate failed foreground recovery while offline -> closed-panel toolbar shows Reconnect.
    loadShouldFail = true;
    const visSpy = vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('hidden');
    document.dispatchEvent(new Event('visibilitychange'));
    visSpy.mockReturnValue('visible');
    document.dispatchEvent(new Event('visibilitychange'));

    await vi.waitFor(() => {
      const reconnectBtn = el.shadowRoot!.querySelector('[data-app-toolbar-reconnect]');
      expect(reconnectBtn).not.toBeNull();
      expect(reconnectBtn!.textContent).toContain('Reconnect');
      const compact = el.shadowRoot!.querySelector('[data-app-compact-status]');
      expect(compact?.getAttribute('data-status-kind')).toBe('error');
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();

    // Click toolbar Reconnect when online -> recovers session, clears button, keeps panel closed, zero requests sent.
    loadShouldFail = false;
    (el.shadowRoot!.querySelector('[data-app-toolbar-reconnect]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-app-toolbar-reconnect]')).toBeNull();
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(requestCalls).toBe(0);
    expect(loadCalls).toBe(3);

    visSpy.mockRestore();
    app.port.close();
  });
});
