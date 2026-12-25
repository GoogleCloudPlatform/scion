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
 * Tests for the artifact target of <scion-chat-file-preview>, the in-place
 * preview opened from artifact chips and links (D23, ptone/scion#3224).
 */

import { describe, it, expect, beforeEach, afterEach, vi } from 'vitest';
import { ArtifactAppController } from '../../artifact-app/app-controller.js';

vi.mock('../code-editor.js', () => ({
  getLanguageFromPath: () => 'plaintext',
}));

const apiFetchMock = vi.fn();
vi.mock('../../../client/api.js', () => ({
  apiFetch: (path: string, options?: RequestInit) => apiFetchMock(path, options),
  extractApiError: (_res: Response, fallback: string) => Promise.resolve(fallback),
}));

await import('./chat-file-preview.js');
type ScionChatFilePreview = import('./chat-file-preview.js').ScionChatFilePreview;
const { ARTIFACT_UNAVAILABLE_MESSAGE } = await import('./chat-file-preview.js');
const { resetPrincipalNames } = await import('../../../client/principal-names.js');

/** The artifact requests made, without the owner and project name lookups. */
function artifactCalls(): string[] {
  return apiFetchMock.mock.calls
    .map((c) => c[0] as string)
    .filter((p) => p.startsWith('/api/v1/artifacts/'));
}

const { ScionArtifactMarkdownFrame: ScionArtifactMarkdownFrameCtor } =
  await import('../artifact-markdown-frame.js');
type ScionArtifactMarkdownFrame =
  import('../artifact-markdown-frame.js').ScionArtifactMarkdownFrame;

const ID = '5f1c2d3e-0000-4000-8000-0000000000aa';

function meta(seq: number, mediaType = 'text/markdown', size = 12) {
  return {
    artifact: {
      id: ID,
      ref: `scion://artifact/${ID}`,
      scopeRef: 'proj-1',
      ownerKind: 'agent',
      ownerRef: 'agent-1',
      title: 'Design notes',
      currentSeq: 3,
    },
    version: {
      seq,
      entryPath: 'design.md',
      state: 'ready',
      files: [{ path: 'design.md', size, sha256: 'x', mediaType }],
    },
  };
}

const VIEW_URL = 'https://view.example.test/v/tok/index.html';

function htmlMeta(seq: number, size = 120) {
  const m = meta(seq);
  m.artifact.title = 'Site';
  m.version.entryPath = 'index.html';
  m.version.files = [
    { path: 'index.html', size, sha256: 'x', mediaType: 'text/html' },
    { path: 'style.css', size: 10, sha256: 'y', mediaType: 'text/css' },
  ];
  return m;
}

function json(body: unknown, status = 200) {
  return { ok: status >= 200 && status < 300, status, json: () => Promise.resolve(body) };
}

function text(body: string) {
  return { ok: true, status: 200, text: () => Promise.resolve(body) };
}

async function open(seq = 0): Promise<ScionChatFilePreview> {
  const el = document.createElement('scion-chat-file-preview') as ScionChatFilePreview;
  document.body.appendChild(el);
  el.target = { kind: 'artifact', id: ID, seq, name: 'Artifact' };
  for (let i = 0; i < 8; i++) {
    await Promise.resolve();
    await el.updateComplete;
  }
  return el;
}

function q<T extends Element = Element>(el: ScionChatFilePreview, sel: string): T | null {
  return el.shadowRoot?.querySelector<T>(sel) ?? null;
}

function buttons(el: ScionChatFilePreview): string[] {
  return Array.from(el.shadowRoot?.querySelectorAll('.footer sl-button') ?? []).map((b) =>
    (b.textContent ?? '').replace(/\s+/g, ' ').trim()
  );
}

describe('scion-chat-file-preview artifact target', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
    apiFetchMock.mockReset();
    resetPrincipalNames();
  });
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('loads the current version and renders Markdown in the sandboxed artifact frame, with the artifact actions', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(
        path.includes('/files/')
          ? text('# Title\n\n![x](https://example.com/x.png)')
          : json(meta(3))
      )
    );
    const el = await open();

    expect(artifactCalls()).toEqual([
      `/api/v1/artifacts/${ID}`,
      `/api/v1/artifacts/${ID}/versions/3/files/design.md?stream=1`,
    ]);
    expect(q(el, 'sl-dialog')?.getAttribute('label')).toBe('Design notes');
    // Artifact Markdown renders only through the artifact viewer's own
    // sandboxed frame component, fed the version's files for its images;
    // never the chat's markdown preview, an <img> in the page, or source.
    expect(q(el, 'scion-markdown-preview')).toBeNull();
    expect(el.shadowRoot?.querySelectorAll('img')).toHaveLength(0);
    expect(q(el, 'scion-code-editor')).toBeNull();
    const frame = q<ScionArtifactMarkdownFrame>(el, 'scion-artifact-markdown-frame');
    expect(frame).toBeInstanceOf(ScionArtifactMarkdownFrameCtor);
    expect(frame?.content).toBe('# Title\n\n![x](https://example.com/x.png)');
    expect(frame?.artifactId).toBe(ID);
    expect(frame?.seq).toBe(3);
    expect(frame?.entryPath).toBe('design.md');
    expect(frame?.files.map((f) => f.path)).toEqual(['design.md']);
    expect(frame?.critic).toBe('off');
    // No name could be looked up here: the owner shows as its short id.
    expect(q(el, '.footer .path')?.textContent).toBe('design.md · owner agent-1 (agent)');
    expect(q(el, '.version-badge')?.textContent?.trim()).toBe('v3 · current');
    expect(buttons(el)).toEqual(['Copy link', 'Open in artifact viewer']);
    const viewer = el.shadowRoot?.querySelectorAll('.footer sl-button')[1];
    expect(viewer?.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${ID}`);
    expect(viewer?.querySelector('sl-icon')?.getAttribute('name')).toBe('box-arrow-up-right');
  });

  it("names the owner and home project in the footer through the viewer's own lookups", async () => {
    apiFetchMock.mockImplementation((path: string) => {
      if (path === '/api/v1/agents/agent-1') return Promise.resolve(json({ name: 'docs-writer' }));
      if (path === '/api/v1/projects/proj-1')
        return Promise.resolve(json({ name: 'web-frontend' }));
      return Promise.resolve(path.includes('/files/') ? text('# T') : json(meta(3)));
    });
    const el = await open();
    expect(q(el, '.footer .path')?.textContent).toBe(
      'design.md · owner docs-writer (agent) · web-frontend'
    );
  });

  it('shows "You" for an artifact the signed-in user owns, without looking them up', async () => {
    const self = '11111111-0000-4000-8000-000000000001';
    apiFetchMock.mockImplementation((path: string) => {
      if (path === '/api/v1/projects/proj-1')
        return Promise.resolve(json({ name: 'web-frontend' }));
      if (path.includes('/files/')) return Promise.resolve(text('# T'));
      if (path.startsWith('/api/v1/artifacts/')) {
        const m = meta(3);
        return Promise.resolve(
          json({ ...m, artifact: { ...m.artifact, ownerKind: 'user', ownerRef: self } })
        );
      }
      return Promise.resolve(json({ displayName: 'Should not be used' }));
    });
    const el = document.createElement('scion-chat-file-preview') as ScionChatFilePreview;
    el.currentUserId = self;
    document.body.appendChild(el);
    el.target = { kind: 'artifact', id: ID, seq: 0, name: 'Artifact' };
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
    expect(q(el, '.footer .path')?.textContent).toBe('design.md · owner You · web-frontend');
    expect(apiFetchMock.mock.calls.map((c) => c[0])).not.toContain(`/api/v1/users/${self}`);
  });

  it('leaves out a home project the viewer cannot read and looks nothing up when unavailable', async () => {
    apiFetchMock.mockImplementation((path: string) => {
      if (path.startsWith('/api/v1/projects/')) return Promise.resolve(json({}, 403));
      if (path.startsWith('/api/v1/agents/')) return Promise.resolve(json({}, 403));
      return Promise.resolve(path.includes('/files/') ? text('# T') : json(meta(3)));
    });
    const el = await open();
    expect(q(el, '.footer .path')?.textContent).toBe('design.md · owner agent-1 (agent)');

    resetPrincipalNames();
    apiFetchMock.mockReset();
    apiFetchMock.mockResolvedValue(json({}, 404));
    el.target = { kind: 'artifact', id: ID, seq: 2, name: 'Artifact' };
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
    expect(q(el, '.footer .path')?.textContent).toBe('');
    expect(apiFetchMock.mock.calls.map((c) => c[0])).toEqual([
      `/api/v1/artifacts/${ID}/versions/2`,
    ]);
  });

  it('loads the pinned version for a reference with a seq', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(path.includes('/files/') ? text('v1 text') : json(meta(1, 'text/plain')))
    );
    const el = await open(1);
    expect(artifactCalls()).toEqual([
      `/api/v1/artifacts/${ID}/versions/1`,
      `/api/v1/artifacts/${ID}/versions/1/files/design.md?stream=1`,
    ]);
    // Non-Markdown text is unchanged: read-only text, no Markdown frame.
    expect(q(el, 'scion-code-editor')).toBeTruthy();
    expect(q(el, 'scion-artifact-markdown-frame')).toBeNull();
    expect(q(el, '.version-badge')?.textContent?.trim()).toBe('v1');
    expect(buttons(el)).toEqual(['Copy link', 'Open in artifact viewer']);
    const viewer = el.shadowRoot?.querySelectorAll('.footer sl-button')[1];
    expect(viewer?.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${ID}/v/1`);
  });

  it('links "Open in artifact viewer" to /v/{seq} when pinned to the current version, and to the current page when unpinned', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(path.includes('/files/') ? text('v3 text') : json(meta(3, 'text/plain')))
    );
    const pinned = await open(3);
    const pinnedViewer = pinned.shadowRoot?.querySelectorAll('.footer sl-button')[1];
    expect(pinnedViewer?.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${ID}/v/3`);

    document.body.innerHTML = '';
    const unpinned = await open(0);
    const unpinnedViewer = unpinned.shadowRoot?.querySelectorAll('.footer sl-button')[1];
    expect(unpinnedViewer?.getAttribute('href')).toBe(`/projects/proj-1/artifacts/${ID}`);
  });

  it.each([403, 404])(
    'shows the same unavailable state for %i, with no title, retry or viewer link',
    async (status) => {
      apiFetchMock.mockResolvedValue(json({}, status));
      const el = await open();
      expect(q(el, 'sl-dialog')?.getAttribute('label')).toBe('Artifact unavailable');
      expect(q(el, '.file-preview-placeholder.error')?.textContent).toContain(
        ARTIFACT_UNAVAILABLE_MESSAGE
      );
      expect(buttons(el)).toEqual(['Copy link', 'Close']);
      expect(q(el, '.footer .path')?.textContent).toBe('');
      expect(q(el, '.version-badge')).toBeNull();
      expect(apiFetchMock).toHaveBeenCalledTimes(1);
    }
  );

  it('shows the same unavailable state when the entry file is refused after the metadata loaded', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(path.includes('/files/') ? json({}, 404) : json(meta(3, 'text/plain')))
    );
    const el = await open();
    expect(q(el, 'sl-dialog')?.getAttribute('label')).toBe('Artifact unavailable');
    expect(q(el, '.footer .path')?.textContent).toBe('');
    expect(q(el, '.version-badge')).toBeNull();
    expect(buttons(el)).toEqual(['Copy link', 'Close']);
  });

  it('does not fetch an entry it would not render, and points to the viewer', async () => {
    apiFetchMock.mockResolvedValue(json(meta(3, 'application/pdf')));
    const el = await open();
    expect(artifactCalls()).toHaveLength(1);
    expect(q(el, '.file-preview-placeholder')?.textContent).toContain(
      'Open it in the artifact viewer'
    );
    expect(buttons(el)).toContain('Open in artifact viewer');
  });

  it("renders an HTML bundle through a minted view in the artifact page's sandboxed frame, never its source", async () => {
    const big = 10 * 1024 * 1024; // over the text preview cap: HTML is not capped
    apiFetchMock.mockImplementation((path: string, options?: RequestInit) =>
      Promise.resolve(
        path.endsWith('/view') && options?.method === 'POST'
          ? json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' })
          : json(htmlMeta(3, big))
      )
    );
    const el = await open();

    // The view is minted under the viewer's session; the entry's bytes are never fetched.
    expect(artifactCalls()).toEqual([
      `/api/v1/artifacts/${ID}`,
      `/api/v1/artifacts/${ID}/versions/3/view`,
    ]);
    expect(
      apiFetchMock.mock.calls.find((c) => (c[0] as string).endsWith('/view'))?.[1]?.method
    ).toBe('POST');
    expect(q(el, 'scion-code-editor')).toBeNull();
    expect(q(el, 'scion-artifact-markdown-frame')).toBeNull();
    const frames = el.shadowRoot?.querySelectorAll('iframe') ?? [];
    expect(frames).toHaveLength(1);
    const frame = frames[0];
    // Exactly the artifact page's frame: scripts on the view's own origin, never with allow-same-origin.
    expect(frame.getAttribute('sandbox')).toBe('allow-scripts');
    expect(frame.getAttribute('sandbox')).not.toContain('allow-same-origin');
    expect(frame.getAttribute('referrerpolicy')).toBe('no-referrer');
    expect(frame.getAttribute('src')).toBe(VIEW_URL);
    expect(frame.hasAttribute('srcdoc')).toBe(false);
    expect(frame.getAttribute('title')).toBe('Site (sandboxed)');
    const bar = (q(el, '.untrusted-bar')?.textContent ?? '').replace(/\s+/g, ' ').trim();
    expect(bar).toBe('Content published by agent-1 (agent) · runs sandboxed, isolated from Scion');
    expect(q(el, 'sl-alert')).toBeNull();
    expect(q(el, '.version-badge')?.textContent?.trim()).toBe('v3 · current');
    expect(buttons(el)).toEqual(['Copy link', 'Open in artifact viewer']);
  });

  it('shows the same bar for a single-file HTML entry with a remote file', async () => {
    const m = htmlMeta(3);
    m.version.files = [
      { path: 'index.html', size: 120, sha256: 'x', mediaType: 'text/html' },
      {
        path: '_remote/abc',
        size: 10,
        sha256: 'y',
        mediaType: 'image/png',
        origin: 'remote',
        fetchStatus: 'ok',
      } as (typeof m.version.files)[number],
    ];
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(
        path.endsWith('/view')
          ? json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' })
          : json(m)
      )
    );
    const el = await open();
    const bar = (q(el, '.untrusted-bar')?.textContent ?? '').replace(/\s+/g, ' ').trim();
    expect(bar).toBe('Content published by agent-1 (agent) · runs sandboxed, isolated from Scion');
    expect(q(el, 'iframe')?.getAttribute('src')).toBe(VIEW_URL);
  });

  it('warns about remote images in an HTML view, as the artifact page does', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(
        path.endsWith('/view')
          ? json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z', remoteImages: true })
          : json(htmlMeta(3))
      )
    );
    const el = await open();
    expect(q(el, 'sl-alert')?.textContent).toContain('Remote images are not loaded');
    expect(q(el, 'iframe')?.getAttribute('src')).toBe(VIEW_URL);
  });

  it('shows the unavailable state when the view is refused', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(path.endsWith('/view') ? json({}, 403) : json(htmlMeta(3)))
    );
    const el = await open();
    expect(q(el, 'iframe')).toBeNull();
    expect(q(el, 'sl-dialog')?.getAttribute('label')).toBe('Artifact unavailable');
    expect(q(el, '.file-preview-placeholder')?.textContent).toContain(ARTIFACT_UNAVAILABLE_MESSAGE);
    expect(buttons(el)).toEqual(['Copy link', 'Close']);
  });

  it('offers Retry when minting the view fails, and renders the view after a retry', async () => {
    let fail = true;
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(
        path.endsWith('/view')
          ? fail
            ? json({}, 500)
            : json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' })
          : json(htmlMeta(3))
      )
    );
    const el = await open();
    expect(q(el, 'iframe')).toBeNull();
    expect(q(el, '.file-preview-placeholder.error')?.textContent).toContain(
      'Could not open the view'
    );
    const retry = Array.from(el.shadowRoot?.querySelectorAll('sl-button') ?? []).find((b) =>
      (b.textContent ?? '').includes('Retry')
    ) as HTMLElement | undefined;
    expect(retry).toBeTruthy();
    fail = false;
    retry!.click();
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
    expect(q(el, 'iframe')?.getAttribute('src')).toBe(VIEW_URL);
  });

  it('shows the expiry notice when an HTML view expires and mints a fresh view on Reload view', async () => {
    const freshUrl = 'https://view.example.test/v/tok-2/index.html';
    let viewCount = 0;
    apiFetchMock.mockImplementation((path: string, options?: RequestInit) => {
      if (path.endsWith('/view') && options?.method === 'POST') {
        viewCount++;
        return Promise.resolve(
          json(
            viewCount === 1
              ? { url: VIEW_URL, expiresAt: '2000-01-01T00:00:00Z' }
              : { url: freshUrl, expiresAt: '2099-01-01T00:00:00Z' }
          )
        );
      }
      return Promise.resolve(json(htmlMeta(3)));
    });
    const el = await open();

    const alert = q(el, 'sl-alert.expired');
    expect(alert).not.toBeNull();
    expect(alert?.textContent).toContain('This view has expired.');
    const reloadBtn = alert?.querySelector('sl-button') as HTMLElement | null;
    expect(reloadBtn?.textContent?.trim()).toBe('Reload view');

    reloadBtn!.click();
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }

    // Re-minted the view directly without re-fetching artifact metadata.
    expect(artifactCalls()).toEqual([
      `/api/v1/artifacts/${ID}`,
      `/api/v1/artifacts/${ID}/versions/3/view`,
      `/api/v1/artifacts/${ID}/versions/3/view`,
    ]);
    expect(q(el, 'sl-alert.expired')).toBeNull();
    expect(q(el, 'iframe')?.getAttribute('src')).toBe(freshUrl);
  });

  it('marks an HTML view expired when its expiresAt timer elapses, and cancels the timer on target change or disconnect', async () => {
    vi.useFakeTimers();
    try {
      vi.setSystemTime(new Date('2026-06-01T12:00:00Z'));
      const soon = new Date('2026-06-01T12:01:00Z').toISOString();
      const later = new Date('2026-06-01T12:05:00Z').toISOString();
      const freshUrl = 'https://view.example.test/v/tok-fresh/index.html';
      let viewCount = 0;
      apiFetchMock.mockImplementation((path: string) => {
        if (path.endsWith('/view')) {
          viewCount++;
          return Promise.resolve(
            json(
              viewCount === 1
                ? { url: VIEW_URL, expiresAt: soon }
                : { url: freshUrl, expiresAt: later }
            )
          );
        }
        return Promise.resolve(json(htmlMeta(3)));
      });

      const el = await open();
      expect(q(el, 'sl-alert.expired')).toBeNull();

      await vi.advanceTimersByTimeAsync(60_000);
      await el.updateComplete;
      expect(q(el, 'sl-alert.expired')?.textContent).toContain('This view has expired.');

      (q(el, 'sl-alert.expired sl-button') as HTMLElement).click();
      for (let i = 0; i < 8; i++) {
        await Promise.resolve();
        await el.updateComplete;
      }
      expect(q(el, 'sl-alert.expired')).toBeNull();
      expect(q(el, 'iframe')?.getAttribute('src')).toBe(freshUrl);

      // Disconnecting cancels the pending timer; reconnecting reschedules it.
      el.remove();
      await vi.advanceTimersByTimeAsync(60_000);
      document.body.appendChild(el);
      await el.updateComplete;
      expect(q(el, 'sl-alert.expired')).toBeNull();

      await vi.advanceTimersByTimeAsync(240_000);
      await el.updateComplete;
      expect(q(el, 'sl-alert.expired')?.textContent).toContain('This view has expired.');

      // Switching target clears the expired state and timer.
      apiFetchMock.mockImplementation((path: string) =>
        Promise.resolve(path.includes('/files/') ? text('# Notes') : json(meta(3)))
      );
      el.target = { kind: 'artifact', id: ID, seq: 1, name: 'Artifact' };
      for (let i = 0; i < 8; i++) {
        await Promise.resolve();
        await el.updateComplete;
      }
      expect(q(el, 'sl-alert.expired')).toBeNull();
    } finally {
      vi.useRealTimers();
    }
  });

  it('aborts an in-flight Reload view when the target changes and discards its late response', async () => {
    let resolveReload: ((value: unknown) => void) | null = null;
    let reloadSignal: AbortSignal | undefined;
    let viewCount = 0;
    apiFetchMock.mockImplementation((path: string, options?: RequestInit) => {
      if (path.endsWith('/view')) {
        viewCount++;
        if (viewCount === 1) {
          return Promise.resolve(json({ url: VIEW_URL, expiresAt: '2000-01-01T00:00:00Z' }));
        }
        reloadSignal = options?.signal ?? undefined;
        return new Promise((resolve) => {
          resolveReload = resolve;
        });
      }
      if (path.includes('/files/')) return Promise.resolve(text('plain text'));
      return Promise.resolve(
        path.endsWith('/versions/1') ? json(meta(1, 'text/plain')) : json(htmlMeta(3))
      );
    });

    const el = await open();
    (q(el, 'sl-alert.expired sl-button') as HTMLElement).click();
    await Promise.resolve();
    expect(reloadSignal).toBeDefined();
    expect(reloadSignal?.aborted).toBe(false);

    // Switch target while Reload view is in flight.
    el.target = { kind: 'artifact', id: ID, seq: 1, name: 'Artifact' };
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
    expect(reloadSignal?.aborted).toBe(true);

    // Resolving the superseded Reload view must not clobber the new target.
    resolveReload!(
      json({
        url: 'https://view.example.test/v/stale/index.html',
        expiresAt: '2099-01-01T00:00:00Z',
      })
    );
    for (let i = 0; i < 4; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
    expect(q(el, 'iframe')).toBeNull();
    expect(q(el, 'scion-code-editor')).not.toBeNull();
  });

  it('handles errors and refusal on Reload view the same as initial view minting', async () => {
    let viewCount = 0;
    let nextStatus = 500;
    apiFetchMock.mockImplementation((path: string) => {
      if (path.endsWith('/view')) {
        viewCount++;
        if (viewCount === 1) {
          return Promise.resolve(json({ url: VIEW_URL, expiresAt: '2000-01-01T00:00:00Z' }));
        }
        return Promise.resolve(json({}, nextStatus));
      }
      return Promise.resolve(json(htmlMeta(3)));
    });

    const el = await open();
    (q(el, 'sl-alert.expired sl-button') as HTMLElement).click();
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
    expect(q(el, 'iframe')).toBeNull();
    expect(q(el, '.file-preview-placeholder.error')?.textContent).toContain(
      'Could not open the view'
    );

    // A 403 during Reload view transitions to the unavailable state.
    viewCount = 0;
    nextStatus = 403;
    const el2 = await open();
    (q(el2, 'sl-alert.expired sl-button') as HTMLElement).click();
    for (let i = 0; i < 8; i++) {
      await Promise.resolve();
      await el2.updateComplete;
    }
    expect(q(el2, 'iframe')).toBeNull();
    expect(q(el2, 'sl-dialog')?.getAttribute('label')).toBe('Artifact unavailable');
    expect(buttons(el2)).toEqual(['Copy link', 'Close']);
  });

  it('revokes the previous image URL when the target changes and on disconnect', async () => {
    const created: string[] = [];
    const revoked: string[] = [];
    const origCreate = URL.createObjectURL;
    const origRevoke = URL.revokeObjectURL;
    URL.createObjectURL = () => {
      const url = `blob:img-${created.length + 1}`;
      created.push(url);
      return url;
    };
    URL.revokeObjectURL = (url: string) => {
      revoked.push(url);
    };
    try {
      apiFetchMock.mockImplementation((path: string) =>
        Promise.resolve(
          path.includes('/files/')
            ? { ok: true, status: 200, blob: () => Promise.resolve(new Blob(['x'])) }
            : json(meta(3, 'image/png'))
        )
      );
      const el = await open();
      expect(created).toEqual(['blob:img-1']);
      expect(q<HTMLImageElement>(el, 'img')?.getAttribute('src')).toBe('blob:img-1');

      // A new target replaces the image: the previous URL is revoked first.
      el.target = { kind: 'artifact', id: ID, seq: 2, name: 'Artifact' };
      for (let i = 0; i < 8; i++) {
        await Promise.resolve();
        await el.updateComplete;
      }
      expect(revoked).toEqual(['blob:img-1']);
      expect(created).toEqual(['blob:img-1', 'blob:img-2']);

      // Disconnecting revokes the current one.
      el.remove();
      expect(revoked).toEqual(['blob:img-1', 'blob:img-2']);
    } finally {
      URL.createObjectURL = origCreate;
      URL.revokeObjectURL = origRevoke;
    }
  });

  it('copies the reference', async () => {
    apiFetchMock.mockResolvedValue(json({}, 404));
    const writeText = vi.fn().mockResolvedValue(undefined);
    Object.defineProperty(navigator, 'clipboard', { value: { writeText }, configurable: true });
    const el = await open(2);
    (el.shadowRoot?.querySelector('.footer sl-button') as HTMLElement).click();
    await Promise.resolve();
    expect(writeText).toHaveBeenCalledWith(`scion://artifact/${ID}@2`);
  });

  describe('specific file preview mode (filePath)', () => {
    function multiFileMeta(seq = 2) {
      return {
        artifact: {
          id: ID,
          ref: `scion://artifact/${ID}`,
          scopeRef: 'proj-1',
          ownerKind: 'agent',
          ownerRef: 'agent-1',
          title: 'Bundle',
          currentSeq: 3,
        },
        version: {
          seq,
          entryPath: 'README.md',
          state: 'ready',
          files: [
            { path: 'README.md', size: 12, sha256: 'a', mediaType: 'text/markdown' },
            { path: 'docs/guide.md', size: 20, sha256: 'b', mediaType: 'text/markdown' },
            { path: 'src/app.js', size: 30, sha256: 'c', mediaType: 'text/javascript' },
            { path: 'img/shot.png', size: 40, sha256: 'd', mediaType: 'image/png' },
            { path: 'extra/page.html', size: 50, sha256: 'e', mediaType: 'text/html' },
            { path: 'report.pdf', size: 60, sha256: 'f', mediaType: 'application/pdf' },
          ],
        },
      };
    }

    async function openFile(filePath: string, seq = 2): Promise<ScionChatFilePreview> {
      const el = document.createElement('scion-chat-file-preview') as ScionChatFilePreview;
      document.body.appendChild(el);
      el.target = {
        kind: 'artifact',
        id: ID,
        seq,
        name: filePath.split('/').pop() ?? filePath,
        filePath,
      };
      for (let i = 0; i < 8; i++) {
        await Promise.resolve();
        await el.updateComplete;
      }
      return el;
    }

    it('renders a non-entry markdown file in the sandboxed artifact frame with Open raw and Download', async () => {
      apiFetchMock.mockImplementation((path: string) =>
        Promise.resolve(path.includes('/files/') ? text('# Guide\n\nBody') : json(multiFileMeta(2)))
      );
      const el = await openFile('docs/guide.md', 2);

      expect(artifactCalls()).toEqual([
        `/api/v1/artifacts/${ID}/versions/2`,
        `/api/v1/artifacts/${ID}/versions/2/files/docs/guide.md?stream=1`,
      ]);
      expect(q(el, 'sl-dialog')?.getAttribute('label')).toBe('guide.md');
      expect(q(el, '.version-badge')?.textContent?.trim()).toBe('v2');
      const frame = q<ScionArtifactMarkdownFrame>(el, 'scion-artifact-markdown-frame');
      expect(frame).toBeInstanceOf(ScionArtifactMarkdownFrameCtor);
      expect(frame?.content).toBe('# Guide\n\nBody');
      expect(frame?.entryPath).toBe('docs/guide.md');
      expect(q(el, '.footer .path')?.textContent).toBe('docs/guide.md');
      expect(buttons(el)).toEqual(['Open raw', 'Download']);
      const [rawBtn, dlBtn] = Array.from(el.shadowRoot!.querySelectorAll('.footer sl-button'));
      expect(rawBtn.getAttribute('href')).toBe(
        `/api/v1/artifacts/${ID}/versions/2/files/docs/guide.md`
      );
      expect(rawBtn.getAttribute('target')).toBe('_blank');
      expect(rawBtn.getAttribute('rel')).toBe('noopener noreferrer');
      expect(dlBtn.getAttribute('href')).toBe(
        `/api/v1/artifacts/${ID}/versions/2/files/docs/guide.md?download=1`
      );
      expect(dlBtn.getAttribute('download')).toBe('guide.md');
    });

    it('renders a non-inline code file in the read-only code editor with Download only', async () => {
      apiFetchMock.mockImplementation((path: string) =>
        Promise.resolve(
          path.includes('/files/') ? text('export const x = 1;\n') : json(multiFileMeta(2))
        )
      );
      const el = await openFile('src/app.js', 2);

      expect(artifactCalls()).toEqual([
        `/api/v1/artifacts/${ID}/versions/2`,
        `/api/v1/artifacts/${ID}/versions/2/files/src/app.js?stream=1`,
      ]);
      const editor = q<HTMLElement & { content: string; readonly: boolean }>(
        el,
        'scion-code-editor'
      );
      expect(editor).not.toBeNull();
      expect(editor?.content).toBe('export const x = 1;\n');
      expect(editor?.hasAttribute('readonly')).toBe(true);
      expect(buttons(el)).toEqual(['Download']);
    });

    it('renders an image file with object URL preview and Open raw + Download', async () => {
      const origCreate = URL.createObjectURL;
      const origRevoke = URL.revokeObjectURL;
      URL.createObjectURL = () => 'blob:shot-1';
      URL.revokeObjectURL = vi.fn();
      try {
        apiFetchMock.mockImplementation((path: string) =>
          Promise.resolve(
            path.includes('/files/')
              ? { ok: true, status: 200, blob: () => Promise.resolve(new Blob(['png'])) }
              : json(multiFileMeta(2))
          )
        );
        const el = await openFile('img/shot.png', 2);
        expect(q<HTMLImageElement>(el, 'img.file-preview-image')?.getAttribute('src')).toBe(
          'blob:shot-1'
        );
        expect(buttons(el)).toEqual(['Open raw', 'Download']);
      } finally {
        URL.createObjectURL = origCreate;
        URL.revokeObjectURL = origRevoke;
      }
    });

    it('renders an HTML entry file via a minted view in the sandboxed frame with Open in new tab and Download', async () => {
      apiFetchMock.mockImplementation((path: string, options?: RequestInit) =>
        Promise.resolve(
          path.endsWith('/view') && options?.method === 'POST'
            ? json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' })
            : json(htmlMeta(3))
        )
      );
      const el = await openFile('index.html', 3);

      expect(artifactCalls()).toEqual([
        `/api/v1/artifacts/${ID}/versions/3`,
        `/api/v1/artifacts/${ID}/versions/3/view`,
      ]);
      const frame = q(el, 'iframe');
      expect(frame?.getAttribute('sandbox')).toBe('allow-scripts');
      expect(frame?.getAttribute('src')).toBe(VIEW_URL);
      expect(buttons(el)).toEqual(['Open in new tab', 'Download']);
      const [openTabBtn] = Array.from(el.shadowRoot!.querySelectorAll('.footer sl-button'));
      expect(openTabBtn.getAttribute('href')).toBe(VIEW_URL);
      expect(openTabBtn.getAttribute('rel')).toBe('noopener noreferrer');
    });

    it('uses content-host viewUrl for Open in new tab while keeping the preview iframe on hub-relative url, and rejects non-http(s) schemes', async () => {
      const hubRelUrl = '/api/v1/artifacts/view/cap-1/index.html';
      const contentViewUrl = 'https://content.example.net/api/v1/artifacts/view/cap-1/index.html';
      apiFetchMock.mockImplementation((path: string, options?: RequestInit) =>
        Promise.resolve(
          path.endsWith('/view') && options?.method === 'POST'
            ? json({ url: hubRelUrl, viewUrl: contentViewUrl, expiresAt: '2099-01-01T00:00:00Z' })
            : json(htmlMeta(3))
        )
      );
      const el = await openFile('index.html', 3);

      expect(q(el, 'iframe')?.getAttribute('src')).toBe(hubRelUrl);
      const [openTabBtn] = Array.from(el.shadowRoot!.querySelectorAll('.footer sl-button'));
      expect(openTabBtn.getAttribute('href')).toBe(contentViewUrl);
      expect(openTabBtn.getAttribute('target')).toBe('_blank');
      expect(openTabBtn.getAttribute('rel')).toBe('noopener noreferrer');
      el.remove();

      apiFetchMock.mockImplementation((path: string, options?: RequestInit) =>
        Promise.resolve(
          path.endsWith('/view') && options?.method === 'POST'
            ? json({
                url: hubRelUrl,
                viewUrl: 'javascript:alert(1)',
                expiresAt: '2099-01-01T00:00:00Z',
              })
            : json(htmlMeta(3))
        )
      );
      const fallbackEl = await openFile('index.html', 3);

      expect(q(fallbackEl, 'iframe')?.getAttribute('src')).toBe(hubRelUrl);
      const [fallbackBtn] = Array.from(
        fallbackEl.shadowRoot!.querySelectorAll('.footer sl-button')
      );
      expect(fallbackBtn.getAttribute('href')).toBe(hubRelUrl);
    });

    it('hides Open in new tab when an HTML entry view expires in filePath mode and restores it on Reload view', async () => {
      const freshUrl = 'https://view.example.test/v/tok-file-2/index.html';
      let viewCount = 0;
      apiFetchMock.mockImplementation((path: string, options?: RequestInit) => {
        if (path.endsWith('/view') && options?.method === 'POST') {
          viewCount++;
          return Promise.resolve(
            json(
              viewCount === 1
                ? { url: VIEW_URL, expiresAt: '2000-01-01T00:00:00Z' }
                : { url: freshUrl, expiresAt: '2099-01-01T00:00:00Z' }
            )
          );
        }
        return Promise.resolve(json(htmlMeta(3)));
      });
      const el = await openFile('index.html', 3);

      expect(q(el, 'sl-alert.expired')?.textContent).toContain('This view has expired.');
      // Expired view hides Open in new tab without falling back to Open raw.
      expect(buttons(el)).toEqual(['Download']);

      (q(el, 'sl-alert.expired sl-button') as HTMLElement).click();
      for (let i = 0; i < 8; i++) {
        await Promise.resolve();
        await el.updateComplete;
      }
      expect(q(el, 'sl-alert.expired')).toBeNull();
      expect(buttons(el)).toEqual(['Open in new tab', 'Download']);
      const [openTabBtn] = Array.from(el.shadowRoot!.querySelectorAll('.footer sl-button'));
      expect(openTabBtn.getAttribute('href')).toBe(freshUrl);
    });

    it('does not mint a view or fetch raw bytes for a non-entry HTML file', async () => {
      apiFetchMock.mockResolvedValue(json(multiFileMeta(2)));
      const el = await openFile('extra/page.html', 2);

      expect(artifactCalls()).toEqual([`/api/v1/artifacts/${ID}/versions/2`]);
      expect(q(el, 'iframe')).toBeNull();
      expect(q(el, 'scion-code-editor')).toBeNull();
      expect(q(el, '.file-preview-placeholder')?.textContent).toContain('Use the Download button');
      expect(buttons(el)).toEqual(['Download']);
    });

    it.each([403, 404])(
      'enforces the same unavailable state for %i in filePath mode without exposing raw or download links',
      async (status) => {
        apiFetchMock.mockResolvedValue(json({}, status));
        const el = await openFile('docs/guide.md', 2);

        expect(q(el, 'sl-dialog')?.getAttribute('label')).toBe('File unavailable');
        expect(q(el, '.file-preview-placeholder.error')?.textContent).toContain(
          ARTIFACT_UNAVAILABLE_MESSAGE
        );
        expect(q(el, '.footer .path')?.textContent).toBe('');
        expect(buttons(el)).toEqual(['Close']);
      }
    );

    it('in standalone mode, opens HTML and raw file views in-app with Back to Scion instead of target="_blank"', async () => {
      const origMatchMedia = window.matchMedia;
      window.matchMedia = vi.fn((query: string) => ({
        matches: query === '(display-mode: standalone)',
        media: query,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      })) as unknown as typeof window.matchMedia;
      try {
        apiFetchMock.mockImplementation((path: string, options?: RequestInit) =>
          Promise.resolve(
            path.endsWith('/view') && options?.method === 'POST'
              ? json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' })
              : json(htmlMeta(3))
          )
        );
        const el = await openFile('index.html', 3);

        const openViewBtn = el.shadowRoot!.querySelector('.standalone-open-view') as HTMLElement;
        expect(openViewBtn).not.toBeNull();
        expect(openViewBtn.hasAttribute('href')).toBe(false);
        expect(openViewBtn.hasAttribute('target')).toBe(false);

        openViewBtn.click();

        const dialog = el.shadowRoot!.querySelector('sl-dialog')!;
        const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
        await vi.waitFor(() => {
          expect(viewer.shadowRoot).not.toBeNull();
          expect(viewer.shadowRoot!.querySelector('.untrusted iframe')).not.toBeNull();
        });
        expect(dialog.hasAttribute('open')).toBe(false);
        expect(viewer.shadowRoot!.querySelector('.back-to-scion-btn')?.textContent).toContain(
          'Back to Scion'
        );
        expect(viewer.shadowRoot!.querySelector('.untrusted iframe')?.getAttribute('src')).toBe(
          VIEW_URL
        );

        (viewer.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement).click();
        await vi.waitFor(() => {
          expect(viewer.shadowRoot?.querySelector('.standalone-shell')).toBeNull();
        });
        expect(dialog.hasAttribute('open')).toBe(true);
        el.remove();

        // Also verify inline raw file path opens in-app without target="_blank".
        apiFetchMock.mockImplementation((path: string) =>
          Promise.resolve(
            path.includes('/files/')
              ? new Response('# Raw standalone guide', { status: 200 })
              : json(multiFileMeta(2))
          )
        );
        const rawEl = await openFile('docs/guide.md', 2);
        const openRawBtn = rawEl.shadowRoot!.querySelector('.standalone-open-raw') as HTMLElement;
        expect(openRawBtn).not.toBeNull();
        expect(openRawBtn.hasAttribute('href')).toBe(false);
        expect(openRawBtn.hasAttribute('target')).toBe(false);

        openRawBtn.click();
        const rawDialog = rawEl.shadowRoot!.querySelector('sl-dialog')!;
        const rawViewer = rawEl.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
        await vi.waitFor(() => {
          expect(rawViewer.shadowRoot?.querySelector('.raw-text')?.textContent).toContain(
            '# Raw standalone guide'
          );
        });
        expect(rawDialog.hasAttribute('open')).toBe(false);

        (rawViewer.shadowRoot!.querySelector('.back-to-scion-btn') as HTMLElement).click();
        await vi.waitFor(() => {
          expect(rawViewer.shadowRoot?.querySelector('.standalone-shell')).toBeNull();
        });
        expect(rawDialog.hasAttribute('open')).toBe(true);
      } finally {
        window.matchMedia = origMatchMedia;
      }
    });

    it('mounts ArtifactAppController for HTML app bundles in chat preview and passes app context to standalone view', async () => {
      const origFeatures = window.__SCION_FEATURES__;
      const origMatchMedia = window.matchMedia;
      window.__SCION_FEATURES__ = { 'hub.artifacts_apps': true };
      window.matchMedia = vi.fn((query: string) => ({
        matches: query === '(display-mode: standalone)',
        media: query,
        addEventListener: vi.fn(),
        removeEventListener: vi.fn(),
      })) as unknown as typeof window.matchMedia;
      let appLoadCalls = 0;
      const appLoadResp = {
        seq: 3,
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
        binding: 'signed-binding-chat',
        expiresAt: new Date(Date.now() + 300_000).toISOString(),
      };
      try {
        const appHtmlMeta = htmlMeta(3);
        appHtmlMeta.version.files.push({
          path: 'scion-app.json',
          size: 128,
          sha256: 'app',
          mediaType: 'application/json',
        });
        appHtmlMeta.version.fileCount = appHtmlMeta.version.files.length;
        apiFetchMock.mockImplementation((path: string, options?: RequestInit) => {
          if (path.endsWith('/app/load') && options?.method === 'POST') {
            appLoadCalls++;
            return Promise.resolve(json(appLoadResp));
          }
          return Promise.resolve(
            path.endsWith('/view') && options?.method === 'POST'
              ? json({ url: VIEW_URL, expiresAt: '2099-01-01T00:00:00Z' })
              : json(appHtmlMeta)
          );
        });
        const el = await openFile('index.html', 3);
        const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
        expect(iframe).not.toBeNull();
        expect(iframe.getAttribute('sandbox')).toBe('allow-scripts');
        const mountSpy = vi.spyOn(ArtifactAppController.prototype, 'mount');
        const cancelSpy = vi.spyOn(ArtifactAppController.prototype, 'cancelPendingProposal');
        const invalidateSpy = vi.spyOn(ArtifactAppController.prototype, 'invalidate');
        const previewPostMessage = vi.fn();
        Object.defineProperty(iframe, 'contentWindow', {
          value: { postMessage: previewPostMessage },
          configurable: true,
        });
        iframe.dispatchEvent(new Event('load'));

        await vi.waitFor(() => {
          expect(previewPostMessage).toHaveBeenCalled();
          expect(appLoadCalls).toBe(1);
        });
        expect(mountSpy).toHaveBeenCalledWith(
          iframe,
          expect.objectContaining({
            seq: 3,
            reviewBridge: null,
            reviewEnabled: false,
          })
        );
        await vi.waitFor(() => {
          expect(el.shadowRoot!.querySelector('.app-mode-toggle')?.textContent).toContain(
            'App panel'
          );
        });

        // Opening in full view cancels any pending proposal on the preview controller
        // and passes app context into <scion-artifact-standalone-view>.
        const openViewBtn = el.shadowRoot!.querySelector('.standalone-open-view') as HTMLElement;
        openViewBtn.click();
        expect(cancelSpy).toHaveBeenCalledWith('mode_change');
        const viewer = el.shadowRoot!.querySelector('scion-artifact-standalone-view')!;
        await vi.waitFor(() => {
          expect(viewer.shadowRoot?.querySelector('.untrusted iframe')).not.toBeNull();
        });
        const standaloneIframe = viewer.shadowRoot!.querySelector(
          '.untrusted iframe'
        ) as HTMLIFrameElement;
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
            'App panel'
          );
        });

        // Switching target to null invalidates the preview controller with 'target_change'.
        invalidateSpy.mockClear();
        el.target = null;
        await el.updateComplete;
        expect(invalidateSpy).toHaveBeenCalledWith('target_change');
      } finally {
        vi.restoreAllMocks();
        window.matchMedia = origMatchMedia;
        if (origFeatures === undefined) {
          delete window.__SCION_FEATURES__;
        } else {
          window.__SCION_FEATURES__ = origFeatures;
        }
      }
    });

    it('invalidates app controller on unmount, on view expiry, and blocks late frame loads when expired or flag-disabled', async () => {
      const origFeatures = window.__SCION_FEATURES__;
      window.__SCION_FEATURES__ = { 'hub.artifacts_apps': true };
      const appLoadResp = {
        seq: 3,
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
        binding: 'signed-binding-chat',
        expiresAt: new Date(Date.now() + 300_000).toISOString(),
      };
      const mountSpy = vi.spyOn(ArtifactAppController.prototype, 'mount');
      const invalidateSpy = vi.spyOn(ArtifactAppController.prototype, 'invalidate');
      try {
        const appHtmlMeta = htmlMeta(3);
        appHtmlMeta.version.files.push({
          path: 'scion-app.json',
          size: 128,
          sha256: 'app',
          mediaType: 'application/json',
        });
        appHtmlMeta.version.fileCount = appHtmlMeta.version.files.length;

        // 1. Short-lived view URL: expiry must invalidate with 'capability_expired',
        //    and a late iframe load must not mount a new controller.
        const shortExpiry = new Date(Date.now() + 40).toISOString();
        apiFetchMock.mockImplementation((path: string, options?: RequestInit) => {
          if (path.endsWith('/app/load') && options?.method === 'POST') {
            return Promise.resolve(json(appLoadResp));
          }
          return Promise.resolve(
            path.endsWith('/view') && options?.method === 'POST'
              ? json({ url: VIEW_URL, expiresAt: shortExpiry })
              : json(appHtmlMeta)
          );
        });
        const el = await openFile('index.html', 3);
        const iframe = el.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
        Object.defineProperty(iframe, 'contentWindow', {
          value: { postMessage: vi.fn() },
          configurable: true,
        });
        iframe.dispatchEvent(new Event('load'));
        await vi.waitFor(() => {
          expect(mountSpy).toHaveBeenCalledTimes(1);
        });

        await vi.waitFor(() => {
          expect(invalidateSpy).toHaveBeenCalledWith('capability_expired');
        });
        mountSpy.mockClear();
        iframe.dispatchEvent(new Event('load'));
        await new Promise((r) => setTimeout(r, 30));
        expect(mountSpy).not.toHaveBeenCalled();

        // Unmounting must invalidate with 'unmount'.
        invalidateSpy.mockClear();
        el.remove();
        expect(invalidateSpy).toHaveBeenCalledWith('unmount');

        // 2. If ARTIFACTS_APPS_FLAG is disabled before iframe load, onHtmlFrameLoad must not mount.
        apiFetchMock.mockImplementation((path: string, options?: RequestInit) => {
          if (path.endsWith('/app/load') && options?.method === 'POST') {
            return Promise.resolve(json(appLoadResp));
          }
          return Promise.resolve(
            path.endsWith('/view') && options?.method === 'POST'
              ? json({ url: VIEW_URL, expiresAt: new Date(Date.now() + 300_000).toISOString() })
              : json(appHtmlMeta)
          );
        });
        const el2 = await openFile('index.html', 3);
        const iframe2 = el2.shadowRoot!.querySelector('.untrusted iframe') as HTMLIFrameElement;
        Object.defineProperty(iframe2, 'contentWindow', {
          value: { postMessage: vi.fn() },
          configurable: true,
        });
        window.__SCION_FEATURES__ = { 'hub.artifacts_apps': false };
        mountSpy.mockClear();
        iframe2.dispatchEvent(new Event('load'));
        await new Promise((r) => setTimeout(r, 30));
        expect(mountSpy).not.toHaveBeenCalled();
        el2.remove();
      } finally {
        vi.restoreAllMocks();
        if (origFeatures === undefined) {
          delete window.__SCION_FEATURES__;
        } else {
          window.__SCION_FEATURES__ = origFeatures;
        }
      }
    });
  });
});
