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
    vi.unstubAllGlobals();
  });

  it('renders nothing when target is null', async () => {
    const el = mount(null);
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.standalone-shell')).toBeNull();
  });

  it('renders an HTML bundle in the sandboxed untrusted frame with fixed Back to Scion and Close controls', async () => {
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

    const backBtn = el.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement;
    expect(backBtn.textContent).toContain('Back to Scion');

    const frame = el.shadowRoot!.querySelector('.untrusted iframe')!;
    expect(frame.getAttribute('src')).toBe(url);
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts');
    expect(frame.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(el.shadowRoot!.querySelector('.untrusted-bar')!.textContent).toContain('alice');

    const closed = vi.fn();
    el.addEventListener('standalone-view-close', closed);
    backBtn.click();
    expect(closed).toHaveBeenCalledTimes(1);

    (el.shadowRoot!.querySelector('.close-btn') as HTMLElement).click();
    expect(closed).toHaveBeenCalledTimes(2);

    window.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape' }));
    expect(closed).toHaveBeenCalledTimes(3);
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

    const postMessageSpy = vi.fn();
    Object.defineProperty(iframe, 'contentWindow', {
      value: { postMessage: postMessageSpy },
      configurable: true,
    });

    iframe.dispatchEvent(new Event('load'));

    await vi.waitFor(() => {
      expect(postMessageSpy).toHaveBeenCalled();
    });
    await vi.waitFor(() => {
      const toggle = el.shadowRoot!.querySelector('.app-mode-toggle');
      expect(toggle).not.toBeNull();
      expect(toggle!.textContent).toContain('Use · App');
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

    port.close();
  });

  it('does not mount ArtifactAppController when ARTIFACTS_APPS_FLAG is disabled', async () => {
    setFeatureFlag(ARTIFACTS_APPS_FLAG, false);
    const fetchSpy = vi.fn();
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
    iframe.dispatchEvent(new Event('load'));
    await new Promise((r) => setTimeout(r, 30));

    expect(fetchSpy).not.toHaveBeenCalled();
    expect(el.shadowRoot!.querySelector('.app-mode-toggle')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-app-panel')).toBeNull();
    expect(el.shadowRoot!.querySelector('scion-app-confirm-dialog')).toBeNull();
  });
});
