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
  afterEach(() => {
    document.body.innerHTML = '';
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
});
