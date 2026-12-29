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

import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';

import {
  ARTIFACTS_APPS_FLAG,
  resetServerFlagStateForTests,
  setFeatureFlag,
} from '../../utils/feature-flags.js';
import { APP_BRIDGE_PROTOCOL } from '../artifact-app/app-bridge.js';
import { ArtifactAppController } from '../artifact-app/app-controller.js';
import './artifact-standalone-view.js';
import type {
  ScionArtifactStandaloneView,
  StandaloneArtifactViewTarget,
} from './artifact-standalone-view.js';

function mount(target: StandaloneArtifactViewTarget | null): ScionArtifactStandaloneView {
  const el = document.createElement(
    'scion-artifact-standalone-view'
  ) as ScionArtifactStandaloneView;
  el.target = target;
  document.body.appendChild(el);
  return el;
}

describe('scion-artifact-standalone-view', () => {
  beforeEach(() => {
    window.__SCION_FEATURES__ = {};
    resetServerFlagStateForTests();
  });

  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
    vi.restoreAllMocks();
    vi.unstubAllGlobals();
  });

  it('renders nothing when target is null', async () => {
    const el = mount(null);
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.standalone-shell')).toBeNull();
  });

  it('renders an HTML bundle in the sandboxed untrusted frame with a single Back to Scion control', async () => {
    const url = 'https://view.example.test/api/v1/artifacts/view/cap-1/index.html';
    const el = mount({
      kind: 'html',
      title: 'Demo report',
      path: 'index.html',
      url,
      owner: 'alice',
    });
    await el.updateComplete;

    const shell = el.shadowRoot!.querySelector('.standalone-shell')!;
    expect(shell).not.toBeNull();
    expect(shell.getAttribute('role')).toBe('dialog');

    const backBtns = el.shadowRoot!.querySelectorAll('.back-to-scion-btn');
    expect(backBtns).toHaveLength(1);
    const backBtn = backBtns[0] as HTMLElement;
    expect(backBtn.textContent).toContain('Back to Scion');
    expect(el.shadowRoot!.querySelector('.close-btn')).toBeNull();
    expect(el.shadowRoot!.querySelector('sl-icon-button[name="x-lg"]')).toBeNull();

    const frame = el.shadowRoot!.querySelector('.untrusted iframe')!;
    expect(frame.getAttribute('src')).toBe(url);
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts');
    expect(frame.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(el.shadowRoot!.querySelector('.untrusted-bar')!.textContent).toContain('alice');

    const closed = vi.fn();
    el.addEventListener('standalone-view-close', closed);
    backBtn.click();
    expect(closed).toHaveBeenCalledTimes(1);

    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(closed).toHaveBeenCalledTimes(2);
  });

  it('visually hides the filename on small screens while keeping it accessible', () => {
    const Ctor = customElements.get('scion-artifact-standalone-view') as unknown as {
      styles?: Array<{ cssText: string }>;
    };
    const cssText = (Ctor.styles ?? []).map((s) => s.cssText).join('\n');
    expect(cssText).toMatch(/@media\s*\(max-width:\s*640px\)\s*\{[^}]*\.standalone-title\s*\{/);
    expect(cssText).toContain('clip-path: inset(50%)');
    expect(cssText).not.toContain('.close-btn');
  });

  it('keeps Confirm: Off visible and preserves closed panel state across standalone reopen', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    sessionStorage.clear();
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/a-confirm/app/load')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                seq: 1,
                ownerDisplayName: 'Game Agent',
                ownerAvailability: 'available',
                digest: 'sha256-confirm',
                actions: [
                  {
                    name: 'move',
                    label: 'Move',
                    mode: 'typed',
                    input: {},
                    output: { ok: { kind: 'boolean' } },
                  },
                ],
                enabled: true,
                binding: 'binding-confirm',
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { board: '---------' },
                stateRevision: 1,
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      })
    );

    const target: StandaloneArtifactViewTarget = {
      kind: 'html',
      title: 'Stateful Game',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-confirm/index.html',
      owner: 'Game Agent',
      app: {
        artifactId: 'a-confirm',
        seq: 1,
        isCurrentVersion: true,
        viewerId: 'u-1',
        allowedFiles: ['index.html'],
      },
    };

    const el = mount(target);
    await el.updateComplete;

    const mountFrame = async () => {
      const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
      Object.defineProperty(iframe, 'contentWindow', {
        value: { postMessage: vi.fn() },
        configurable: true,
      });
      iframe.dispatchEvent(new Event('load'));
      await vi.waitFor(() => {
        expect(el.shadowRoot!.querySelector('.app-mode-toggle')).not.toBeNull();
      });
    };

    await mountFrame();

    // Stateful app starts with panel closed.
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();

    // Open panel, enable Confirm: Off, then close panel.
    (el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-panel')).not.toBeNull();
    });
    const panel = el.shadowRoot!.querySelector('scion-app-panel')!;
    panel.dispatchEvent(
      new CustomEvent('app-panel-autoconfirm-change', {
        detail: { enabled: true },
        bubbles: true,
        composed: true,
      })
    );
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).not.toBeNull();
    });
    panel.dispatchEvent(new CustomEvent('app-panel-close', { bubbles: true, composed: true }));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    });

    // Confirm: Off stays visible in the standalone header with no duplicate close button.
    expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.close-btn')).toBeNull();

    // Close and reopen standalone view: panel remains closed and Confirm: Off stays visible.
    el.target = null;
    await el.updateComplete;
    el.target = target;
    await el.updateComplete;
    await mountFrame();

    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).not.toBeNull();

    // Tapping Confirm: Off restores confirmation without opening the panel.
    (el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]') as HTMLButtonElement).click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('[data-app-toolbar-confirm-off]')).toBeNull();
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    sessionStorage.clear();
  });

  it('renders a raw image without fetching its text bytes', async () => {
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);

    const el = mount({
      kind: 'raw',
      title: 'Screenshot',
      path: 'shot.png',
      rawUrl: '/api/v1/artifacts/a-1/versions/1/files/shot.png',
      streamUrl: '/api/v1/artifacts/a-1/versions/1/files/shot.png?stream=1',
      mediaType: 'image/png',
    });
    await el.updateComplete;

    const img = el.shadowRoot!.querySelector('.raw-image-wrap img')!;
    expect(img.getAttribute('src')).toBe('/api/v1/artifacts/a-1/versions/1/files/shot.png');
    expect(fetchSpy).not.toHaveBeenCalled();
  });

  it('fetches and displays raw text via streamUrl and supports retry after error', async () => {
    let calls = 0;
    const fetchSpy = vi.fn(() => {
      calls++;
      if (calls === 1) {
        return Promise.resolve(new Response('boom', { status: 500 }));
      }
      return Promise.resolve(
        new Response('# Raw markdown\n<script>alert(1)</script>', { status: 200 })
      );
    });
    vi.stubGlobal('fetch', fetchSpy);

    const el = mount({
      kind: 'raw',
      title: 'Notes',
      path: 'notes.md',
      rawUrl: '/api/v1/artifacts/a-1/versions/1/files/notes.md',
      streamUrl: '/api/v1/artifacts/a-1/versions/1/files/notes.md?stream=1',
      mediaType: 'text/markdown',
    });

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.state-box p')?.textContent).toContain('500');
    });
    expect(fetchSpy).toHaveBeenCalledWith(
      '/api/v1/artifacts/a-1/versions/1/files/notes.md?stream=1',
      expect.objectContaining({ credentials: 'include' })
    );

    const retry = el.shadowRoot!.querySelector('.state-box sl-button') as HTMLElement;
    retry.click();

    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.raw-text')?.textContent).toContain('# Raw markdown');
    });
    // Raw text is escaped in <code>, never parsed as HTML.
    expect(el.shadowRoot!.querySelector('.raw-text script')).toBeNull();
  });

  it('mounts ArtifactAppController and trusted chrome for HTML app bundles when ARTIFACTS_APPS_FLAG is enabled', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    const loadResp = {
      seq: 2,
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
      binding: 'signed-secret-binding',
      expiresAt: new Date(Date.now() + 300_000).toISOString(),
    };
    const fetchSpy = vi.fn((input: RequestInfo | URL, init?: RequestInit) => {
      const url =
        typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
      if (url.endsWith('/api/v1/artifacts/a-app/app/load') && init?.method === 'POST') {
        return Promise.resolve(
          new Response(JSON.stringify(loadResp), {
            status: 200,
            headers: { 'Content-Type': 'application/json' },
          })
        );
      }
      return Promise.resolve(new Response('{}', { status: 200 }));
    });
    vi.stubGlobal('fetch', fetchSpy);

    const el = mount({
      kind: 'html',
      title: 'Interactive Todo',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-app/index.html',
      owner: 'Todo Agent',
      app: {
        artifactId: 'a-app',
        seq: 2,
        isCurrentVersion: true,
        viewerId: 'u-1',
        allowedFiles: ['index.html'],
      },
    });
    await el.updateComplete;

    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    expect(iframe.getAttribute('sandbox')).toBe('allow-scripts');

    const mountSpy = vi.spyOn(ArtifactAppController.prototype, 'mount');
    const invalidateSpy = vi.spyOn(ArtifactAppController.prototype, 'invalidate');
    const postMessageSpy = vi.fn();
    Object.defineProperty(iframe, 'contentWindow', {
      value: { postMessage: postMessageSpy },
      configurable: true,
    });

    iframe.dispatchEvent(new Event('load'));

    await vi.waitFor(() => {
      expect(postMessageSpy).toHaveBeenCalled();
    });
    expect(mountSpy).toHaveBeenCalledWith(
      iframe,
      expect.objectContaining({
        artifactId: 'a-app',
        seq: 2,
        isCurrentVersion: true,
        reviewBridge: null,
        reviewEnabled: false,
      })
    );
    await vi.waitFor(() => {
      const toggle = el.shadowRoot!.querySelector('.app-mode-toggle');
      expect(toggle).not.toBeNull();
      expect(toggle!.textContent).toContain('App panel');
      expect(toggle!.getAttribute('aria-expanded')).toBe('true');
    });

    // Complete bridge handshake and verify panel + confirm dialog chrome.
    const [boot, targetOrigin, transfer] = postMessageSpy.mock.calls[0] as [
      { type: string; mountId: string; generation: number },
      string,
      Transferable[],
    ];
    expect(boot.type).toBe(`${APP_BRIDGE_PROTOCOL}:bootstrap`);
    expect(targetOrigin).toBe('*');
    const port = transfer[0] as MessagePort;
    port.start();
    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'ready',
      correlationId: 'frame:ready',
      payload: { file: 'index.html', channels: ['app'] },
    });

    // Toggle <scion-app-panel> open via the standalone bar button.
    const toggleBtn = el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLButtonElement;
    toggleBtn.click();
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-panel')).not.toBeNull();
    });

    // Proposing an action opens <scion-app-confirm-dialog> inside the standalone shell
    // and Escape does not close the standalone viewer while confirmation is pending.
    port.postMessage({
      protocol: APP_BRIDGE_PROTOCOL,
      mountId: boot.mountId,
      generation: boot.generation,
      type: 'propose',
      correlationId: 'req-1',
      payload: { action: 'add_task', input: { title: 'Buy milk' } },
    });
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).not.toBeNull();
    });

    const closed = vi.fn();
    el.addEventListener('standalone-view-close', closed);
    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(closed).not.toHaveBeenCalled();

    // Closing the viewer (target = null) invalidates the controller and clears chrome.
    invalidateSpy.mockClear();
    el.target = null;
    await el.updateComplete;
    expect(invalidateSpy).toHaveBeenCalledWith('target_change');
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).toBeNull();

    port.close();
  });

  it('invalidates previous app controller on target switch and on element unmount', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    const makeLoadResp = (seq: number, owner: string) => ({
      seq,
      ownerDisplayName: owner,
      digest: `sha256-${owner}`,
      actions: [
        {
          name: 'ping',
          label: 'Ping',
          mode: 'typed',
          input: {},
          output: { ok: { kind: 'boolean' } },
        },
      ],
      enabled: true,
      binding: `binding-${owner}`,
      expiresAt: new Date(Date.now() + 300_000).toISOString(),
    });
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/a-one/app/load')) {
          return Promise.resolve(
            new Response(JSON.stringify(makeLoadResp(1, 'Agent One')), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        if (url.includes('/a-two/app/load')) {
          return Promise.resolve(
            new Response(JSON.stringify(makeLoadResp(4, 'Agent Two')), {
              status: 200,
              headers: { 'Content-Type': 'application/json' },
            })
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      })
    );

    const events: string[] = [];
    const origMount = ArtifactAppController.prototype.mount;
    const origInvalidate = ArtifactAppController.prototype.invalidate;
    vi.spyOn(ArtifactAppController.prototype, 'mount').mockImplementation(function (
      this: ArtifactAppController,
      frame,
      opts
    ) {
      events.push(`mount:${opts.artifactId}`);
      return origMount.call(this, frame, opts);
    });
    vi.spyOn(ArtifactAppController.prototype, 'invalidate').mockImplementation(function (
      this: ArtifactAppController,
      reason
    ) {
      events.push(`invalidate:${reason}`);
      return origInvalidate.call(this, reason);
    });

    const el = mount({
      kind: 'html',
      title: 'App One',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-1/index.html',
      owner: 'Agent One',
      app: {
        artifactId: 'a-one',
        seq: 1,
        isCurrentVersion: true,
        viewerId: 'u-1',
        allowedFiles: ['index.html'],
      },
    });
    await el.updateComplete;

    const frameA = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    Object.defineProperty(frameA, 'contentWindow', {
      value: { postMessage: vi.fn() },
      configurable: true,
    });
    frameA.dispatchEvent(new Event('load'));
    await vi.waitFor(() => {
      expect(el.shadowRoot!.querySelector('.app-mode-toggle')).not.toBeNull();
    });

    // Switch to artifact B: A's controller must invalidate before B mounts, with no stale chrome.
    events.length = 0;
    el.target = {
      kind: 'html',
      title: 'App Two',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-2/index.html',
      owner: 'Agent Two',
      app: {
        artifactId: 'a-two',
        seq: 4,
        isCurrentVersion: true,
        viewerId: 'u-1',
        allowedFiles: ['index.html'],
      },
    };
    await el.updateComplete;
    expect(events).toEqual(['invalidate:target_change']);
    expect(el.shadowRoot!.querySelector('.app-mode-toggle')).toBeNull();

    const frameB = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    Object.defineProperty(frameB, 'contentWindow', {
      value: { postMessage: vi.fn() },
      configurable: true,
    });
    frameB.dispatchEvent(new Event('load'));
    await vi.waitFor(() => {
      expect(events).toContain('mount:a-two');
    });
    expect(events.indexOf('invalidate:target_change')).toBeLessThan(events.indexOf('mount:a-two'));

    // Removing the element from the DOM must invalidate with 'unmount'.
    events.length = 0;
    el.remove();
    expect(events).toContain('invalidate:unmount');
  });

  it('does not mount ArtifactAppController when ARTIFACTS_APPS_FLAG is disabled', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, false);
    const fetchSpy = vi.fn();
    vi.stubGlobal('fetch', fetchSpy);
    const mountSpy = vi.spyOn(ArtifactAppController.prototype, 'mount');

    const el = mount({
      kind: 'html',
      title: 'Interactive Todo',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-app/index.html',
      owner: 'Todo Agent',
      app: {
        artifactId: 'a-app',
        seq: 2,
        isCurrentVersion: true,
        viewerId: 'u-1',
        allowedFiles: ['index.html'],
      },
    });
    await el.updateComplete;

    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    const postMessageSpy = vi.fn();
    Object.defineProperty(iframe, 'contentWindow', {
      value: { postMessage: postMessageSpy },
      configurable: true,
    });
    iframe.dispatchEvent(new Event('load'));
    await new Promise((r) => setTimeout(r, 30));

    expect(mountSpy).not.toHaveBeenCalled();
    expect(postMessageSpy).not.toHaveBeenCalled();
    expect(fetchSpy).not.toHaveBeenCalled();
    expect(el.shadowRoot!.querySelector('.app-mode-toggle')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).toBeNull();
  });

  it('waits for scion-app-panel updateComplete before calling scrollIntoView on open', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, true);
    vi.stubGlobal(
      'fetch',
      vi.fn((input: RequestInfo | URL) => {
        const url =
          typeof input === 'string' ? input : input instanceof URL ? input.toString() : input.url;
        if (url.includes('/a-scroll/app/load')) {
          return Promise.resolve(
            new Response(
              JSON.stringify({
                seq: 1,
                ownerDisplayName: 'Game Agent',
                ownerAvailability: 'available',
                digest: 'sha256-scroll',
                actions: [
                  {
                    name: 'move',
                    label: 'Move',
                    mode: 'typed',
                    input: {},
                    output: { ok: { kind: 'boolean' } },
                  },
                ],
                enabled: true,
                binding: 'binding-scroll',
                expiresAt: new Date(Date.now() + 300_000).toISOString(),
                stateScope: 'shared',
                state: { board: '---------' },
                stateRevision: 1,
              }),
              { status: 200, headers: { 'Content-Type': 'application/json' } }
            )
          );
        }
        return Promise.resolve(new Response('{}', { status: 200 }));
      })
    );

    const el = mount({
      kind: 'html',
      title: 'Stateful Game',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-scroll/index.html',
      owner: 'Game Agent',
      app: {
        artifactId: 'a-scroll',
        seq: 1,
        isCurrentVersion: true,
        viewerId: 'u-1',
        allowedFiles: ['index.html'],
      },
    });
    await el.updateComplete;

    const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
    Object.defineProperty(iframe, 'contentWindow', {
      value: { postMessage: vi.fn() },
      configurable: true,
    });
    iframe.dispatchEvent(new Event('load'));

    await vi.waitFor(() => {
      const toggle = el.shadowRoot!.querySelector('.app-mode-toggle');
      expect(toggle).not.toBeNull();
      expect(toggle!.getAttribute('aria-expanded')).toBe('false');
    });
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();

    // Defer scion-app-panel's updateComplete to verify scrollIntoView waits for it.
    let resolvePanelUpdate!: () => void;
    const deferredUpdate = new Promise<boolean>((resolve) => {
      resolvePanelUpdate = () => resolve(true);
    });
    const PanelCtor = customElements.get('scion-app-panel');
    expect(PanelCtor).toBeDefined();
    const origUpdateDesc = Object.getOwnPropertyDescriptor(
      Object.getPrototypeOf(PanelCtor!.prototype),
      'updateComplete'
    );
    const scrollSpy = vi.fn();
    Object.defineProperty(PanelCtor!.prototype, 'updateComplete', {
      configurable: true,
      get: () => deferredUpdate,
    });
    const origScrollIntoView = PanelCtor!.prototype.scrollIntoView;
    PanelCtor!.prototype.scrollIntoView = scrollSpy;

    try {
      const toggleBtn = el.shadowRoot!.querySelector('.app-mode-toggle') as HTMLButtonElement;
      toggleBtn.click();
      await el.updateComplete;
      // Flush microtasks after parent updateComplete; scrollIntoView must still wait for child.
      await Promise.resolve();
      await Promise.resolve();
      expect(el.shadowRoot!.querySelector('scion-app-panel')).not.toBeNull();
      expect(scrollSpy).not.toHaveBeenCalled();

      resolvePanelUpdate();
      await vi.waitFor(() => {
        expect(scrollSpy).toHaveBeenCalledWith({ behavior: 'smooth', block: 'nearest' });
      });
    } finally {
      if (origUpdateDesc) {
        Object.defineProperty(PanelCtor!.prototype, 'updateComplete', origUpdateDesc);
      } else {
        delete (PanelCtor!.prototype as unknown as Record<string, unknown>).updateComplete;
      }
      PanelCtor!.prototype.scrollIntoView = origScrollIntoView;
    }
  });

  it('renders native Live toggle and available/queued indicator and dispatches events without opening EventSource', async () => {
    const eventSourceSpy = vi.fn();
    vi.stubGlobal('EventSource', eventSourceSpy);

    const el = mount({
      kind: 'html',
      title: 'Live Dashboard',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-live/index.html',
      owner: 'Owner',
    });
    el.liveRefreshEnabled = true;
    el.liveRefreshActive = false;
    el.availableSeq = 4;
    el.deferredReload = false;
    await el.updateComplete;

    expect(eventSourceSpy).not.toHaveBeenCalled();

    const toggleBtn = el.shadowRoot!.querySelector(
      '[data-testid="standalone-live-toggle"]'
    ) as HTMLButtonElement | null;
    expect(toggleBtn).not.toBeNull();
    expect(toggleBtn!.tagName).toBe('BUTTON');
    expect(toggleBtn!.getAttribute('aria-pressed')).toBe('false');

    const availBtn = el.shadowRoot!.querySelector(
      '[data-testid="standalone-live-available"]'
    ) as HTMLButtonElement | null;
    expect(availBtn).not.toBeNull();
    expect(availBtn!.textContent?.trim()).toBe('v4 available');

    let toggled = 0;
    let reloaded = 0;
    el.addEventListener('live-toggle', () => toggled++);
    el.addEventListener('live-reload', () => reloaded++);
    toggleBtn!.click();
    availBtn!.click();
    expect(toggled).toBe(1);
    expect(reloaded).toBe(1);

    el.liveRefreshActive = true;
    el.deferredReload = true;
    await el.updateComplete;
    expect(toggleBtn!.getAttribute('aria-pressed')).toBe('true');
    expect(availBtn!.textContent?.trim()).toBe('v4 queued');
  });

  it('renders Review control only for eligible HTML targets and dispatches standalone-view-review', async () => {
    const el = mount({
      kind: 'html',
      title: 'Dashboard',
      path: 'index.html',
      url: 'https://view.example.test/api/v1/artifacts/view/cap-rev/index.html',
      owner: 'alice',
      artifactId: 'a-rev',
      seq: 3,
    });
    await el.updateComplete;

    // Hidden by default when reviewEnabled is false.
    expect(el.shadowRoot!.querySelector('[data-testid="standalone-review-btn"]')).toBeNull();

    // Visible when reviewEnabled is true for HTML targets.
    el.reviewEnabled = true;
    await el.updateComplete;
    const revBtn = el.shadowRoot!.querySelector(
      '[data-testid="standalone-review-btn"]'
    ) as HTMLElement | null;
    expect(revBtn).not.toBeNull();
    expect(revBtn!.textContent).toContain('Review');
    expect(revBtn!.getAttribute('variant')).toBe('default');

    const onReview = vi.fn();
    el.addEventListener('standalone-view-review', onReview);
    revBtn!.click();
    expect(onReview).toHaveBeenCalledTimes(1);
    expect((onReview.mock.calls[0][0] as CustomEvent).detail).toEqual({
      artifactId: 'a-rev',
      seq: 3,
      path: 'index.html',
    });

    el.reviewActive = true;
    await el.updateComplete;
    expect(revBtn!.getAttribute('variant')).toBe('primary');

    // Never rendered for raw targets even if reviewEnabled is true.
    el.target = {
      kind: 'raw',
      title: 'Notes',
      path: 'notes.md',
      rawUrl: '/api/v1/artifacts/a-1/versions/1/files/notes.md',
      streamUrl: '/api/v1/artifacts/a-1/versions/1/files/notes.md?stream=1',
      mediaType: 'text/markdown',
    };
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('[data-testid="standalone-review-btn"]')).toBeNull();
  });
});
