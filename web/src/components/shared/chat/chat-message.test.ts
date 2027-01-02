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
 * Tests for <scion-chat-message>: clickable @mentions and attachment previews.
 *
 * Rendered mentions carry the slug in `data-mention` and report a click as a
 * composed `mention-click` event — the message cannot resolve a slug itself,
 * only the chat page knows the member roster.
 *
 * Text attachments render as a short read-only editor slice fetched from the
 * attachment endpoint; everything else stays a download chip.
 */

import { describe, it, expect, beforeEach, afterEach } from 'vitest';
import { vi } from 'vitest';
import { setPreferredTimeZone } from '../../../utils/time.js';
import type { ScionChatAvatar } from './chat-avatar.js';

const renderFragmentSpy = vi.fn();

// A stand-in for marked + DOMPurify. It reproduces the shapes the mention
// post-processing has to cope with — paragraphs, fenced code, inline code and
// links — without pulling the real parser into the test.
vi.mock('../../../utils/markdown.js', () => {
  const render = (markdown: string): string =>
    `<p>${markdown
      .replace(/```([\s\S]*?)```/g, '</p><pre><code>$1</code></pre><p>')
      .replace(/`([^`]+)`/g, '<code>$1</code>')
      .replace(/\[([^\]]+)\]\(([^)]+)\)/g, '<a href="$2" title="see $1">$1</a>')}</p>`;
  return {
    getMarkdownRenderer: () =>
      Promise.resolve({
        render,
        renderFragment: (markdown: string, options?: unknown) => {
          renderFragmentSpy(markdown, options);
          const tpl = document.createElement('template');
          tpl.innerHTML = render(markdown);
          return tpl.content;
        },
      }),
  };
});

// The real editor pulls the CodeMirror bundle in on connect; the preview
// tests only care about what the message hands it.
vi.mock('../code-editor.js', () => ({
  getLanguageFromPath: (path: string) => (path.endsWith('.go') ? 'go' : 'plaintext'),
}));

const apiFetchMock = vi.fn();
vi.mock('../../../client/api.js', () => ({
  apiFetch: (path: string, options?: RequestInit) => apiFetchMock(path, options),
}));

vi.mock('../../../utils/toast.js', () => ({ showToast: vi.fn() }));

await import('./chat-message.js');
const { showToast } = await import('../../../utils/toast.js');
type ScionChatMessage = import('./chat-message.js').ScionChatMessage;
type AttachmentRefInfo = import('./chat-message.js').AttachmentRefInfo;

/** Mount a message and wait for the async markdown render to land. */
async function mount(body: string): Promise<ScionChatMessage> {
  const el = document.createElement('scion-chat-message') as ScionChatMessage;
  el.body = body;
  document.body.appendChild(el);
  await el.updateComplete;
  // renderContent() resolves the renderer promise, then re-renders.
  await Promise.resolve();
  await el.updateComplete;
  return el;
}

function mentions(el: ScionChatMessage): HTMLElement[] {
  return Array.from(el.shadowRoot?.querySelectorAll('.md-content .mention') ?? []);
}

describe('scion-chat-message @mentions', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders mentions as clickable spans carrying the slug', async () => {
    const el = await mount('ping @native-chat-lead about this');
    const spans = mentions(el);

    expect(spans).toHaveLength(1);
    expect(spans[0].classList.contains('clickable')).toBe(true);
    expect(spans[0].getAttribute('data-mention')).toBe('native-chat-lead');
    expect(spans[0].getAttribute('tabindex')).toBe('0');
    expect(spans[0].getAttribute('role')).toBe('button');
    expect(spans[0].textContent).toBe('@native-chat-lead');
  });

  it('activates mention-click with Enter and Space from keyboard focus', async () => {
    const el = await mount('hello @coder');
    const seen: string[] = [];
    const onMentionClick = (e: Event): void => {
      seen.push((e as CustomEvent<{ slug: string }>).detail.slug);
    };
    document.addEventListener('mention-click', onMentionClick);
    try {
      const span = mentions(el)[0];
      span.focus();
      const enter = new KeyboardEvent('keydown', {
        key: 'Enter',
        bubbles: true,
        composed: true,
        cancelable: true,
      });
      span.dispatchEvent(enter);
      expect(enter.defaultPrevented).toBe(true);

      const space = new KeyboardEvent('keydown', {
        key: ' ',
        bubbles: true,
        composed: true,
        cancelable: true,
      });
      span.dispatchEvent(space);
      expect(space.defaultPrevented).toBe(true);
    } finally {
      document.removeEventListener('mention-click', onMentionClick);
    }

    expect(seen).toEqual(['coder', 'coder']);
  });

  it('does not add button semantics to a mention nested inside a markdown link', async () => {
    const el = await mount('see [@coder](https://example.com)');
    const span = mentions(el)[0];
    expect(span.getAttribute('data-mention')).toBe('coder');
    expect(span.hasAttribute('tabindex')).toBe(false);
    expect(span.hasAttribute('role')).toBe(false);
  });

  it('evaluates mention-contextmenu selection at pointerdown and only when covering the mention', async () => {
    const el = await mount('check `token` and @coder');
    const span = mentions(el)[0];
    const code = el.shadowRoot!.querySelector('code')!;
    const sel = window.getSelection()!;
    const seen: string[] = [];
    el.addEventListener('mention-contextmenu', (e): void => {
      seen.push((e as CustomEvent<{ slug: string }>).detail.slug);
    });

    try {
      // 1. Selection covering a sibling element does not suppress mention-contextmenu.
      const siblingRange = document.createRange();
      siblingRange.selectNodeContents(code);
      sel.removeAllRanges();
      sel.addRange(siblingRange);
      span.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          composed: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      span.dispatchEvent(
        new MouseEvent('contextmenu', {
          bubbles: true,
          composed: true,
          cancelable: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      expect(seen).toEqual(['coder']);

      // 2. macOS word selection created after pointerdown does not suppress mention-contextmenu.
      sel.removeAllRanges();
      span.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          composed: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      const wordRange = document.createRange();
      wordRange.selectNodeContents(span);
      sel.addRange(wordRange);
      span.dispatchEvent(
        new MouseEvent('contextmenu', {
          bubbles: true,
          composed: true,
          cancelable: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      expect(seen).toEqual(['coder', 'coder']);

      // 3. Selection already covering @coder at pointerdown suppresses mention-contextmenu.
      span.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          composed: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      span.dispatchEvent(
        new MouseEvent('contextmenu', {
          bubbles: true,
          composed: true,
          cancelable: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      expect(seen).toEqual(['coder', 'coder']);
    } finally {
      sel.removeAllRanges();
    }
  });

  it('clears browser-created press selection when mention-contextmenu is handled and expires stale press snapshots', async () => {
    vi.useFakeTimers();
    try {
      const el = await mount('hello @coder');
      const span = mentions(el)[0];
      const sel = window.getSelection()!;
      const handled: string[] = [];
      el.addEventListener('mention-contextmenu', (e): void => {
        e.preventDefault();
        handled.push((e as CustomEvent<{ slug: string }>).detail.slug);
      });

      // 1. Handled mention-contextmenu clears selection created after pointerdown so a repeat right-click still fires.
      for (let i = 0; i < 2; i++) {
        span.dispatchEvent(
          new PointerEvent('pointerdown', {
            bubbles: true,
            composed: true,
            button: 2,
            clientX: 10,
            clientY: 10,
          })
        );
        const wordRange = document.createRange();
        wordRange.selectNodeContents(span);
        sel.removeAllRanges();
        sel.addRange(wordRange);
        const ctx = new MouseEvent('contextmenu', {
          bubbles: true,
          composed: true,
          cancelable: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        });
        span.dispatchEvent(ctx);
        expect(ctx.defaultPrevented).toBe(true);
        expect(sel.rangeCount).toBe(0);
      }
      expect(handled).toEqual(['coder', 'coder']);

      // 2. Once CONTEXT_PRESS_WINDOW_MS expires, an earlier uncovered press does not mask a live selection.
      span.dispatchEvent(
        new PointerEvent('pointerdown', {
          bubbles: true,
          composed: true,
          button: 2,
          clientX: 10,
          clientY: 10,
        })
      );
      vi.advanceTimersByTime(1100);
      const laterRange = document.createRange();
      laterRange.selectNodeContents(span);
      sel.addRange(laterRange);
      const staleCtx = new MouseEvent('contextmenu', {
        bubbles: true,
        composed: true,
        cancelable: true,
        button: 2,
        clientX: 10,
        clientY: 10,
      });
      span.dispatchEvent(staleCtx);
      expect(staleCtx.defaultPrevented).toBe(false);
      expect(handled).toEqual(['coder', 'coder']);
      sel.removeAllRanges();
    } finally {
      vi.useRealTimers();
    }
  });

  it('does not treat a collapsed Caret selection as covering the message when getComposedRanges re-targets to a host', async () => {
    const el = await mount('hello @coder');
    // Chromium re-targets a collapsed Caret inside an unrelated shadow tree to
    // a non-collapsed StaticRange spanning the shadow host in light DOM.
    const retargeted = {
      collapsed: false,
      startContainer: document.body,
      startOffset: 0,
      endContainer: document.body,
      endOffset: document.body.childNodes.length,
    } as StaticRange;
    const spy = vi.spyOn(window, 'getSelection').mockReturnValue({
      type: 'Caret',
      isCollapsed: true,
      rangeCount: 1,
      getComposedRanges: () => [retargeted],
    } as unknown as Selection);
    try {
      expect(el.hasSelectionForContextMenu(el)).toBe(false);
    } finally {
      spy.mockRestore();
    }
  });

  it('emits a composed mention-click with the slug when a mention is clicked', async () => {
    const el = await mount('hello @coder');
    const seen: string[] = [];
    document.addEventListener('mention-click', (e) => {
      seen.push((e as CustomEvent<{ slug: string }>).detail.slug);
    });

    mentions(el)[0].dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(seen).toEqual(['coder']);
  });

  it('leaves @mentions inside a fenced code block as literal text', async () => {
    const el = await mount('run this:\n```\ngit commit --author @coder\n```\nthanks @lead');

    // Only the mention outside the fence is a reference to anyone.
    expect(mentions(el).map((m) => m.getAttribute('data-mention'))).toEqual(['lead']);

    const pre = el.shadowRoot?.querySelector('.md-content pre');
    expect(pre?.querySelector('.mention')).toBeNull();
    expect(pre?.textContent).toContain('git commit --author @coder');
  });

  it('leaves @mentions inside an inline code span as literal text', async () => {
    const el = await mount('pass `--to @coder` when you ping @lead');

    expect(mentions(el).map((m) => m.getAttribute('data-mention'))).toEqual(['lead']);
    expect(el.shadowRoot?.querySelector('.md-content code')?.textContent).toBe('--to @coder');
  });

  it('does not rewrite @mentions sitting inside tag attributes', async () => {
    const el = await mount('see [the docs](https://example.com/@coder)');

    expect(mentions(el)).toHaveLength(0);
    const link = el.shadowRoot?.querySelector('.md-content a');
    expect(link?.getAttribute('href')).toBe('https://example.com/@coder');
    expect(link?.getAttribute('title')).toBe('see the docs');
  });

  it('styles a mention that opens the message body', async () => {
    const el = await mount('@lead please review');

    expect(mentions(el).map((m) => m.getAttribute('data-mention'))).toEqual(['lead']);
  });

  it('stays silent when the click misses a mention', async () => {
    const el = await mount('no mentions here');
    const listener = vi.fn();
    document.addEventListener('mention-click', listener);

    const content = el.shadowRoot?.querySelector('.md-content') as HTMLElement;
    content.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(listener).not.toHaveBeenCalled();
  });

  it('converts @<email> to a clickable mention only for known Scion users (ptone/scion#8133)', async () => {
    const el = await mount('cc @alice@example.com and @unknown@example.com; mail user@example.com');
    // Before roster arrives, neither @email is known so none should highlight.
    expect(mentions(el)).toHaveLength(0);

    // Once members arrive on the thread, known user email renders & acts as that user's mention.
    el.members = [{ name: 'Alice Smith', email: 'alice@example.com', kind: 'user' }];
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const spans = mentions(el);
    expect(spans).toHaveLength(1);
    expect(spans[0].getAttribute('data-mention')).toBe('alice-smith');
    expect(spans[0].textContent).toBe('@alice-smith');

    const seen: string[] = [];
    const onMentionClick = (e: Event): void => {
      seen.push((e as CustomEvent<{ slug: string }>).detail.slug);
    };
    document.addEventListener('mention-click', onMentionClick);
    try {
      spans[0].dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    } finally {
      document.removeEventListener('mention-click', onMentionClick);
    }
    expect(seen).toEqual(['alice-smith']);

    const content = el.shadowRoot?.querySelector('.md-content');
    expect(content?.textContent).toBe(
      'cc @alice-smith and @unknown@example.com; mail user@example.com'
    );
  });
});

describe('scion-chat-message attachment previews', () => {
  /** Mount a message carrying attachment refs and let the preview fetch land. */
  async function mountAttachments(refs: AttachmentRefInfo[]): Promise<ScionChatMessage> {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.attachmentRefs = refs;
    document.body.appendChild(el);
    await settle(el);
    return el;
  }

  /** Drain the fetch microtasks and the renders they trigger. */
  async function settle(el: ScionChatMessage): Promise<void> {
    for (let i = 0; i < 5; i++) {
      await Promise.resolve();
      await el.updateComplete;
    }
  }

  function editorIn(root: ParentNode | null | undefined): HTMLElement | null {
    return root?.querySelector('scion-code-editor') ?? null;
  }

  function respondWith(text: string): void {
    apiFetchMock.mockResolvedValue({ ok: true, status: 200, text: () => Promise.resolve(text) });
  }

  function respondWithImage(): void {
    apiFetchMock.mockResolvedValue({
      ok: true,
      status: 200,
      blob: () => Promise.resolve(new Blob(['fake-bytes'], { type: 'image/png' })),
    });
  }

  /**
   * The full-attachment overlay is the reusable `<scion-chat-file-preview>`
   * — a nested shadow root, with its own async load. Drain both shadow
   * roots' microtasks/renders.
   */
  async function previewDialog(el: ScionChatMessage): Promise<HTMLElement | null> {
    for (let i = 0; i < 8; i++) {
      const preview = el.shadowRoot?.querySelector('scion-chat-file-preview') as
        | (HTMLElement & { updateComplete: Promise<boolean> })
        | null;
      if (!preview) {
        await Promise.resolve();
        continue;
      }
      await preview.updateComplete;
      await Promise.resolve();
    }
    const preview = el.shadowRoot?.querySelector('scion-chat-file-preview');
    return (
      (preview?.shadowRoot?.querySelector('sl-dialog.file-preview-dialog') as HTMLElement) ?? null
    );
  }

  beforeEach(() => {
    document.body.innerHTML = '';
    apiFetchMock.mockReset();
    // Without an observer the component fetches straight away, which is the
    // path these tests exercise.
    vi.stubGlobal('IntersectionObserver', undefined);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  it('previews a text attachment as a read-only editor slice', async () => {
    respondWith('package main\n\nfunc main() {}\n');
    const el = await mountAttachments([
      { id: 'att-go', name: 'main.go', mime: 'text/plain', size: 42 },
    ]);

    expect(apiFetchMock).toHaveBeenCalledWith(
      '/api/v1/chat/attachments/att-go?stream=1',
      undefined
    );

    const preview = el.shadowRoot?.querySelector('.attachment-preview');
    expect(preview?.querySelector('.preview-filename')?.textContent).toBe('main.go');

    const editor = editorIn(preview);
    expect(editor).not.toBeNull();
    expect(editor?.hasAttribute('readonly')).toBe(true);
    expect(editor?.getAttribute('language')).toBe('go');
    expect((editor as unknown as { content: string }).content).toBe(
      'package main\n\nfunc main() {}\n'
    );
  });

  it('clips the slice to the first lines of the file', async () => {
    const lines = Array.from({ length: 60 }, (_, i) => `line ${i + 1}`);
    respondWith(lines.join('\n'));
    const el = await mountAttachments([
      { id: 'att-long', name: 'notes.txt', mime: 'text/plain', size: 600 },
    ]);

    const editor = editorIn(el.shadowRoot?.querySelector('.attachment-preview'));
    const shown = (editor as unknown as { content: string }).content.split('\n');
    expect(shown).toHaveLength(40);
    expect(shown[39]).toBe('line 40');
  });

  it('expands to an overlay holding the whole file', async () => {
    const lines = Array.from({ length: 60 }, (_, i) => `line ${i + 1}`);
    respondWith(lines.join('\n'));
    const el = await mountAttachments([
      { id: 'att-expand', name: 'notes.txt', mime: 'text/plain', size: 600 },
    ]);

    expect(el.shadowRoot?.querySelector('scion-chat-file-preview')).toBeNull();

    const expand = el.shadowRoot?.querySelector(
      'sl-icon-button[name="arrows-angle-expand"]'
    ) as HTMLElement;
    expand.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);
    const dialog = await previewDialog(el);

    expect(dialog?.getAttribute('label')).toBe('notes.txt');
    expect((editorIn(dialog) as unknown as { content: string }).content.split('\n')).toHaveLength(
      60
    );
    expect(dialog?.querySelector('sl-button[href]')?.getAttribute('href')).toBe(
      '/api/v1/chat/attachments/att-expand?download=1'
    );
  });

  it('offers a forced-attachment download link beside every preview (including markdown)', async () => {
    respondWith('# Hello\nworld');
    const el = await mountAttachments([
      { id: 'att-dl', name: 'notes.md', mime: 'text/markdown', size: 13 },
    ]);

    const download = el.shadowRoot?.querySelector(
      '.preview-actions sl-icon-button[name="download"]'
    );
    expect(download?.getAttribute('href')).toBe('/api/v1/chat/attachments/att-dl?download=1');
    expect(download?.getAttribute('download')).toBe('notes.md');
  });

  it('leaves binary and oversized attachments as forced-attachment download chips', async () => {
    const el = await mountAttachments([
      { id: 'att-zip', name: 'bundle.zip', mime: 'application/zip', size: 1024 },
      { id: 'att-pdf', name: 'report.pdf', mime: 'application/pdf', size: 1024 },
      { id: 'att-huge', name: 'huge.log', mime: 'text/plain', size: 5 * 1024 * 1024 },
    ]);

    expect(el.shadowRoot?.querySelectorAll('.attachment-preview')).toHaveLength(0);
    const chips = el.shadowRoot?.querySelectorAll('.download-chip');
    expect(chips).toHaveLength(3);
    expect(Array.from(chips ?? []).map((c) => c.getAttribute('href'))).toEqual([
      '/api/v1/chat/attachments/att-zip?download=1',
      '/api/v1/chat/attachments/att-pdf?download=1',
      '/api/v1/chat/attachments/att-huge?download=1',
    ]);
    expect(apiFetchMock).not.toHaveBeenCalled();
  });

  it('keeps .html, .svg, and related markup attachments strictly download-only (never inline)', async () => {
    const el = await mountAttachments([
      { id: 'att-html', name: 'report.html', mime: 'text/html', size: 256 },
      { id: 'att-htm', name: 'page.htm', mime: 'text/html', size: 128 },
      { id: 'att-xhtml', name: 'doc.xhtml', mime: 'application/xhtml+xml', size: 128 },
      { id: 'att-shtml', name: 'ssi.shtml', mime: 'text/html', size: 128 },
      { id: 'att-mhtml', name: 'archive.mhtml', mime: 'multipart/related', size: 512 },
      { id: 'att-mht', name: 'snap.mht', mime: 'multipart/related', size: 512 },
      { id: 'att-svg', name: 'diagram.svg', mime: 'image/svg+xml', size: 300 },
    ]);

    expect(el.shadowRoot?.querySelector('.attachment-images')).toBeNull();
    expect(el.shadowRoot?.querySelectorAll('img.attachment-image')).toHaveLength(0);
    expect(el.shadowRoot?.querySelectorAll('.attachment-preview')).toHaveLength(0);
    const chips = el.shadowRoot?.querySelectorAll('.download-chip');
    expect(chips).toHaveLength(7);
    expect(Array.from(chips ?? []).map((c) => c.getAttribute('href'))).toEqual([
      '/api/v1/chat/attachments/att-html?download=1',
      '/api/v1/chat/attachments/att-htm?download=1',
      '/api/v1/chat/attachments/att-xhtml?download=1',
      '/api/v1/chat/attachments/att-shtml?download=1',
      '/api/v1/chat/attachments/att-mhtml?download=1',
      '/api/v1/chat/attachments/att-mht?download=1',
      '/api/v1/chat/attachments/att-svg?download=1',
    ]);
    expect(apiFetchMock).not.toHaveBeenCalled();
  });

  it('keeps crafted markup filenames (trailing spaces/dots, NTFS ADS, uppercase) download-only even with text/plain MIME', async () => {
    const el = await mountAttachments([
      { id: 'att-sp', name: 'report.html ', mime: 'text/plain', size: 128 },
      { id: 'att-dot', name: 'report.html.', mime: 'text/plain', size: 128 },
      { id: 'att-ads1', name: 'report.html:stream.txt', mime: 'text/plain', size: 128 },
      { id: 'att-ads2', name: 'diagram.svg:stream.txt', mime: 'text/plain', size: 128 },
      { id: 'att-up', name: 'REPORT.HTML', mime: 'text/plain', size: 128 },
    ]);

    expect(el.shadowRoot?.querySelector('.attachment-images')).toBeNull();
    expect(el.shadowRoot?.querySelectorAll('.attachment-preview')).toHaveLength(0);
    const chips = el.shadowRoot?.querySelectorAll('.download-chip');
    expect(chips).toHaveLength(5);
    expect(apiFetchMock).not.toHaveBeenCalled();
  });

  it('expands an image into the overlay rather than a new tab', async () => {
    respondWithImage();
    const el = await mountAttachments([
      { id: 'att-img', name: 'shot.png', mime: 'image/png', size: 2048 },
    ]);
    apiFetchMock.mockClear();

    // No anchor around the thumbnail — the click stays in the page.
    expect(el.shadowRoot?.querySelector('.attachment-images a')).toBeNull();
    expect(el.shadowRoot?.querySelector('scion-chat-file-preview')).toBeNull();

    const button = el.shadowRoot?.querySelector('.image-expand') as HTMLElement;
    expect(button.querySelector('img.attachment-image')?.getAttribute('src')).toBe(
      '/api/v1/chat/attachments/att-img'
    );

    button.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);
    const dialog = await previewDialog(el);

    expect(dialog?.getAttribute('label')).toBe('shot.png');
    // The overlay fetches the image itself (for uniform 403/404 handling)
    // and renders it from an object URL, not the bare attachment URL.
    expect(apiFetchMock).toHaveBeenCalledWith(
      '/api/v1/chat/attachments/att-img?view=true&stream=1',
      expect.anything()
    );
    const img = dialog?.querySelector('img.file-preview-image');
    expect(img?.getAttribute('src')).toMatch(/^blob:/);
    // Nothing is fetched as text for an image.
    expect(editorIn(dialog)).toBeNull();
  });

  it('gives an image thumbnail an expand and a download action', async () => {
    respondWithImage();
    const el = await mountAttachments([
      { id: 'att-img', name: 'shot.png', mime: 'image/png', size: 2048 },
    ]);

    const actions = el.shadowRoot?.querySelector('.image-preview-wrapper .image-actions');
    expect(actions).not.toBeNull();

    const download = actions?.querySelector('sl-icon-button[name="download"]');
    expect(download?.getAttribute('href')).toBe('/api/v1/chat/attachments/att-img?download=1');
    expect(download?.getAttribute('download')).toBe('shot.png');

    // The toolbar's expand opens the same overlay the thumbnail does.
    const expand = actions?.querySelector(
      'sl-icon-button[name="arrows-angle-expand"]'
    ) as HTMLElement;
    expand.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);
    const dialog = await previewDialog(el);

    expect(dialog?.getAttribute('label')).toBe('shot.png');
    expect(dialog?.querySelector('img.file-preview-image')?.getAttribute('src')).toMatch(/^blob:/);
  });

  it('closes the overlay when it is dismissed, so a click outside ends it', async () => {
    const el = await mountAttachments([
      { id: 'att-img', name: 'shot.png', mime: 'image/png', size: 2048 },
    ]);

    const button = el.shadowRoot?.querySelector('.image-expand') as HTMLElement;
    button.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);
    const dialog = await previewDialog(el);
    expect(dialog).not.toBeNull();

    // sl-dialog closes itself on an overlay click and reports sl-after-hide.
    dialog!.dispatchEvent(new CustomEvent('sl-after-hide', { bubbles: true, composed: true }));
    await settle(el);

    expect(el.shadowRoot?.querySelector('scion-chat-file-preview')).toBeNull();
  });

  it('does not refetch or reset the overlay on an unrelated chat-message re-render', async () => {
    respondWith('package main\n\nfunc main() {}\n');
    const el = await mountAttachments([
      { id: 'att-stable', name: 'main.go', mime: 'text/plain', size: 42 },
    ]);

    const expand = el.shadowRoot?.querySelector(
      'sl-icon-button[name="arrows-angle-expand"]'
    ) as HTMLElement;
    expand.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);
    await previewDialog(el);

    apiFetchMock.mockClear();

    // A re-render triggered by something unrelated to the overlay (a
    // reaction, a read receipt, an SSE edit, the parent thread re-rendering)
    // must not rebuild the preview target and refetch it.
    el.requestUpdate();
    await settle(el);

    expect(apiFetchMock).not.toHaveBeenCalled();
    expect(el.shadowRoot?.querySelector('scion-chat-file-preview')).not.toBeNull();
  });

  it('keeps the Source/Rendered toggle across an unrelated chat-message re-render', async () => {
    respondWith('# Heading\n\nBody text.\n');
    const el = await mountAttachments([
      { id: 'att-md', name: 'notes.md', mime: 'text/markdown', size: 30 },
    ]);

    const expand = el.shadowRoot?.querySelector(
      'sl-icon-button[name="arrows-angle-expand"]'
    ) as HTMLElement;
    expand.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);
    const dialog = await previewDialog(el);

    const sourceButton = Array.from(dialog?.querySelectorAll('sl-button') ?? []).find((b) =>
      b.textContent?.includes('Source')
    ) as HTMLElement;
    expect(sourceButton).toBeDefined();
    sourceButton.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));
    await settle(el);

    const preview = el.shadowRoot?.querySelector('scion-chat-file-preview');
    expect(
      Array.from(preview?.shadowRoot?.querySelectorAll('sl-button') ?? []).some((b) =>
        b.textContent?.includes('Preview')
      )
    ).toBe(true);

    // An unrelated parent re-render must not reset the toggle back to the
    // rendered view.
    el.requestUpdate();
    await settle(el);

    expect(
      Array.from(preview?.shadowRoot?.querySelectorAll('sl-button') ?? []).some((b) =>
        b.textContent?.includes('Preview')
      )
    ).toBe(true);
  });

  it('reports a failed fetch inside the preview instead of an empty editor', async () => {
    apiFetchMock.mockResolvedValue({ ok: false, status: 404, text: () => Promise.resolve('') });
    const el = await mountAttachments([
      { id: 'att-gone', name: 'gone.txt', mime: 'text/plain', size: 12 },
    ]);

    const preview = el.shadowRoot?.querySelector('.attachment-preview');
    expect(editorIn(preview)).toBeNull();
    expect(preview?.querySelector('.preview-placeholder.error')?.textContent).toContain('404');
  });
});

// ---------------------------------------------------------------------------
// Path-link entity patterns (#1148)
// ---------------------------------------------------------------------------

describe('scion-chat-message path links', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  function pathLinks(el: ScionChatMessage): HTMLElement[] {
    return Array.from(el.shadowRoot?.querySelectorAll('.md-content .path-link') ?? []);
  }

  it('renders /workspace/... paths as clickable path links', async () => {
    const el = await mount('check /workspace/src/main.go for details');
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/workspace/src/main.go');
    expect(links[0].textContent).toBe('/workspace/src/main.go');
    expect(links[0].classList.contains('entity-link')).toBe(true);
    expect(links[0].classList.contains('path-link')).toBe(true);
  });

  it('renders /scion-volumes/... paths as clickable path links', async () => {
    const el = await mount('see /scion-volumes/scratchpad/reports/summary.md');
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/scion-volumes/scratchpad/reports/summary.md');
  });

  it('renders /workspace/.scion-volumes/... paths as clickable path links', async () => {
    const el = await mount('read /workspace/.scion-volumes/data/output.json');
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/workspace/.scion-volumes/data/output.json');
  });

  it('does not link directory paths without a file extension', async () => {
    const el = await mount('look in /workspace/src/components for the code');
    const links = pathLinks(el);

    expect(links).toHaveLength(0);
  });

  it('does not link directory paths (no file extension)', async () => {
    const el = await mount('check /scion-volumes/scratchpad/projects for details');
    const links = pathLinks(el);

    expect(links).toHaveLength(0);
  });

  it('stops at spaces (paths with spaces are not linkable)', async () => {
    // Spaces are ambiguous in prose — the regex stops at whitespace.
    const el = await mount('see /workspace/my-file.txt here');
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/workspace/my-file.txt');
  });

  it('does not match arbitrary absolute paths like /etc/passwd', async () => {
    const el = await mount('file at /etc/passwd is dangerous');
    const links = pathLinks(el);

    expect(links).toHaveLength(0);
  });

  it('does not match relative paths', async () => {
    const el = await mount('look at src/main.go for the code');
    const links = pathLinks(el);

    expect(links).toHaveLength(0);
  });

  it('leaves path links inside fenced code blocks as literal text', async () => {
    const el = await mount(
      'run:\n```\ncat /workspace/src/main.go\n```\nthen check /workspace/README.md'
    );
    const links = pathLinks(el);

    // Only the one outside the fence should be linked.
    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/workspace/README.md');
  });

  it('emits a composed path-link-click event when a path link is clicked', async () => {
    const el = await mount('see /workspace/src/main.go');
    const seen: string[] = [];
    document.addEventListener('path-link-click', (e) => {
      seen.push((e as CustomEvent<{ path: string }>).detail.path);
    });

    const link = pathLinks(el)[0];
    link.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(seen).toEqual(['/workspace/src/main.go']);
  });

  it('gives path links a "#" href and keeps the click on the page', async () => {
    const el = await mount('see /workspace/src/main.go');
    const link = pathLinks(el)[0];
    // Positive control: the link exists, so the href check is not vacuous.
    expect(link).toBeDefined();
    expect(link.getAttribute('href')).toBe('#');

    const click = new MouseEvent('click', { bubbles: true, composed: true, cancelable: true });
    link.dispatchEvent(click);
    expect(click.defaultPrevented).toBe(true);
  });

  it('keeps a middle-click on a path link from opening a tab', async () => {
    const el = await mount('see /workspace/src/main.go and [the docs](https://example.com/docs)');
    const link = pathLinks(el)[0];
    expect(link).toBeDefined();
    const aux = new MouseEvent('auxclick', {
      bubbles: true,
      composed: true,
      cancelable: true,
      button: 1,
    });
    link.dispatchEvent(aux);
    expect(aux.defaultPrevented).toBe(true);

    // Positive control: a middle-click on an ordinary external link is left alone.
    const external = el.shadowRoot?.querySelector<HTMLAnchorElement>(
      '.md-content a[href="https://example.com/docs"]'
    );
    expect(external).toBeTruthy();
    const externalAux = new MouseEvent('auxclick', {
      bubbles: true,
      composed: true,
      cancelable: true,
      button: 1,
    });
    external?.dispatchEvent(externalAux);
    expect(externalAux.defaultPrevented).toBe(false);
  });

  it('does not include trailing sentence punctuation in path links', async () => {
    const el = await mount(
      'results are in /scion-volumes/scratchpad/final-summary.md. Check them.'
    );
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/scion-volumes/scratchpad/final-summary.md');
    expect(links[0].textContent).toBe('/scion-volumes/scratchpad/final-summary.md');
  });

  it('renders multiple path links in the same message', async () => {
    const el = await mount('compare /workspace/a.ts and /scion-volumes/data/b.ts');
    const links = pathLinks(el);

    expect(links).toHaveLength(2);
    expect(links[0].dataset.filePath).toBe('/workspace/a.ts');
    expect(links[1].dataset.filePath).toBe('/scion-volumes/data/b.ts');
  });

  it('links file paths inside backtick code spans', async () => {
    const el = await mount('see `/scion-volumes/scratchpad/report.md` for results');
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/scion-volumes/scratchpad/report.md');
  });

  it('links extensionless known filenames like Makefile and Dockerfile', async () => {
    const el = await mount('see /workspace/src/Makefile for build targets');
    const links = pathLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/workspace/src/Makefile');
  });

  it('does not double-link paths already inside markdown links', async () => {
    // The mocked renderer turns `[text](url)` into `<a href="url">text</a>`.
    // Using the path as both the link text and the URL means the path
    // string appears inside the anchor's text content — exactly the case
    // that would produce a nested <a> tag if path-linking ran unconditionally
    // on that text.
    const el = await mount(
      'check [/scion-volumes/data/report.md](/scion-volumes/data/report.md) for details'
    );
    const links = pathLinks(el);

    // The markdown link itself becomes one .path-link; the path inside its
    // label must NOT be re-wrapped in a nested path-link.
    expect(links).toHaveLength(1);
    expect(links[0].dataset.filePath).toBe('/scion-volumes/data/report.md');

    const anchor = el.shadowRoot?.querySelector('.md-content a');
    expect(anchor?.querySelector('a')).toBeNull();

    // A markdown link to an external URL whose label looks like a path must
    // not produce any .path-link at all.
    const extEl = await mount(
      'check [/scion-volumes/data/report.md](https://example.com/report) for details'
    );
    expect(pathLinks(extEl)).toHaveLength(0);
    expect(extEl.shadowRoot?.querySelector('.md-content a')?.querySelector('a')).toBeNull();
  });
});

// ---------------------------------------------------------------------------
// GitHub shortform issue/PR reference links (owner/repo#N)
// ---------------------------------------------------------------------------

describe('scion-chat-message GitHub shortform refs', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  function ghRefLinks(el: ScionChatMessage): HTMLAnchorElement[] {
    return Array.from(
      el.shadowRoot?.querySelectorAll('.md-content .gh-ref-link') ?? []
    ) as HTMLAnchorElement[];
  }

  it('renders owner/repo#N as a link to the GitHub issue page', async () => {
    const el = await mount('see ptone/scion#2217 for details');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe('https://github.com/ptone/scion/issues/2217');
    expect(links[0].textContent).toBe('ptone/scion#2217');
    expect(links[0].getAttribute('target')).toBe('_blank');
    expect(links[0].getAttribute('rel')).toBe('noopener noreferrer');
  });

  it('excludes trailing sentence punctuation from the match', async () => {
    const el = await mount('fixed in ptone/scion#2217. Thanks!');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].textContent).toBe('ptone/scion#2217');
    expect(links[0].getAttribute('href')).toBe('https://github.com/ptone/scion/issues/2217');
  });

  it('excludes surrounding parentheses from the match', async () => {
    const el = await mount('see the fix (ptone/scion#2217) for context');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].textContent).toBe('ptone/scion#2217');
  });

  it('does not double-link a ref already inside an existing link', async () => {
    // The mocked renderer turns `[text](url)` into `<a href="url">text</a>`.
    const el = await mount(
      'see [ptone/scion#2217](https://github.com/ptone/scion/issues/2217) for details'
    );
    const links = ghRefLinks(el);

    expect(links).toHaveLength(0);
    const anchor = el.shadowRoot?.querySelector('.md-content a');
    expect(anchor?.querySelector('a')).toBeNull();
  });

  it('does not link a ref embedded in a URL path (preceded by /)', async () => {
    const el = await mount('see https://example.com/ptone/scion#2217 for details');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(0);
  });

  it('does not link the tail of a longer slash-separated path', async () => {
    // Neither the whole thing nor the `b/c#12` tail is a valid ref: a repo
    // can never contain `/`, and `b`/`c` are each preceded by `/`.
    const el = await mount('path is a/b/c#12 in the tree');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(0);
  });

  it('leaves refs inside an inline code span as literal text', async () => {
    const el = await mount('run `git log ptone/scion#2217` to check');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(0);
    expect(el.shadowRoot?.querySelector('.md-content code')?.textContent).toBe(
      'git log ptone/scion#2217'
    );
  });

  it('leaves refs inside a fenced code block as literal text', async () => {
    const el = await mount('run:\n```\necho ptone/scion#2217\n```\nthen see ptone/scion#2218');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].textContent).toBe('ptone/scion#2218');
    const pre = el.shadowRoot?.querySelector('.md-content pre');
    expect(pre?.querySelector('.gh-ref-link')).toBeNull();
  });

  it('does not link a bare #123 with no owner/repo', async () => {
    const el = await mount('see #123 for details');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(0);
  });

  it('links alongside an adjacent file path without interference', async () => {
    const el = await mount('check /workspace/src/main.go and ptone/scion#2217');
    const links = ghRefLinks(el);
    const paths = Array.from(
      el.shadowRoot?.querySelectorAll('.md-content .path-link') ?? []
    ) as HTMLElement[];

    expect(links).toHaveLength(1);
    expect(links[0].textContent).toBe('ptone/scion#2217');
    expect(paths).toHaveLength(1);
    expect(paths[0].dataset.filePath).toBe('/workspace/src/main.go');
  });

  it('renders multiple refs in the same message', async () => {
    const el = await mount('see ptone/scion#2217 and GoogleCloudPlatform/scion#2081');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(2);
    expect(links[0].getAttribute('href')).toBe('https://github.com/ptone/scion/issues/2217');
    expect(links[1].getAttribute('href')).toBe(
      'https://github.com/GoogleCloudPlatform/scion/issues/2081'
    );
  });

  it('links a mixed-case owner', async () => {
    const el = await mount('see PTone/Scion#42 for details');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe('https://github.com/PTone/Scion/issues/42');
    expect(links[0].textContent).toBe('PTone/Scion#42');
  });

  it('does not link when a word character trails the number (R1)', async () => {
    const el = await mount('see foo/bar#12abc for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('does not link when an underscore trails the number (R1)', async () => {
    const el = await mount('see foo/bar#12_x for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('does not link a scheme-less host like example.com/foo#12 (O1)', async () => {
    const el = await mount('see example.com/foo#12 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('does not link a dotted prefix like user.name/repo#1 (O1)', async () => {
    const el = await mount('see user.name/repo#1 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('does not link mid-word after a non-ASCII prefix like äptone/scion#1 (O1)', async () => {
    const el = await mount('see äptone/scion#1 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('rejects a repo of just dots, e.g. ptone/.#1 (O2)', async () => {
    const el = await mount('see ptone/.#1 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('rejects a repo of just dots, e.g. ptone/..#1 (O2)', async () => {
    const el = await mount('see ptone/..#1 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('links a 39-character owner, the GitHub max length (O3)', async () => {
    const owner = 'a'.repeat(39);
    const el = await mount(`see ${owner}/repo#1 for details`);
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe(`https://github.com/${owner}/repo/issues/1`);
  });

  it('does not link a 40-character owner, one past the GitHub max length (O3)', async () => {
    const owner = 'a'.repeat(40);
    const el = await mount(`see ${owner}/repo#1 for details`);
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('links a repo that starts with a dot, e.g. ptone/.github#1 (round 2 R1)', async () => {
    const el = await mount('see ptone/.github#1 for details');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].getAttribute('href')).toBe('https://github.com/ptone/.github/issues/1');
    expect(links[0].textContent).toBe('ptone/.github#1');
  });

  it('does not slide past a hyphen after the dot exclusion blocks it (N1)', async () => {
    const el = await mount('see user.foo-bar/repo#1 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('does not link when a trailing unicode letter follows the number (N2)', async () => {
    const el = await mount('see ptone/scion#12é for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('does not link when the owner is preceded by an underscore (N2)', async () => {
    const el = await mount('see _ptone/scion#1 for details');
    expect(ghRefLinks(el)).toHaveLength(0);
  });

  it('re-emits the boundary character unchanged (round 3 R1)', async () => {
    const el = await mount('x (a/b#1),c/d#2 e/f#3');
    expect(ghRefLinks(el).map((a) => a.textContent)).toEqual(['a/b#1', 'c/d#2', 'e/f#3']);
    expect(el.shadowRoot?.querySelector('.md-content p')?.textContent).toBe(
      'x (a/b#1),c/d#2 e/f#3'
    );
  });

  it('links a ref at the very start of the message (round 3 R2)', async () => {
    const el = await mount('ptone/scion#2217 is fixed');
    const links = ghRefLinks(el);

    expect(links).toHaveLength(1);
    expect(links[0].textContent).toBe('ptone/scion#2217');
  });
});

describe('scion-chat-message cross-project label', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('shows cross-project label when senderProjectSlug is set', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'Hello from another project';
    el.sender = 'agent:remote-bot';
    el.senderName = 'remote-bot';
    el.fromAgent = true;
    el.showHeader = true;
    el.senderProjectSlug = 'other-project';
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const label = el.shadowRoot?.querySelector('.cross-project-label');
    expect(label).toBeTruthy();
    expect(label?.textContent).toContain('other-project');
  });

  it('hides cross-project label when senderProjectSlug is empty', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'Hello from same project';
    el.sender = 'agent:local-bot';
    el.senderName = 'local-bot';
    el.fromAgent = true;
    el.showHeader = true;
    el.senderProjectSlug = '';
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const label = el.shadowRoot?.querySelector('.cross-project-label');
    expect(label).toBeNull();
  });
});

// A message sent with an agent delegated credential names the agent as the
// sender and the issuer as "authorized by" (.design/agent-delegation.md
// §14.5). Ordinary messages show no such line.
describe('scion-chat-message authorized-by line', () => {
  const alice = { id: 'u-alice', displayName: 'Alice Example', email: 'alice@example.com' };
  const bob = { id: 'u-bob', displayName: '', email: 'bob@example.com' };
  const found = (user: object) => ({ ok: true, status: 200, json: () => Promise.resolve(user) });
  const notFound = { ok: false, status: 404, json: () => Promise.resolve({}) };
  const forbidden = { ok: false, status: 403, json: () => Promise.resolve({}) };
  const serverError = { ok: false, status: 500, json: () => Promise.resolve({}) };

  beforeEach(async () => {
    document.body.innerHTML = '';
    apiFetchMock.mockReset();
    const { resetUserDirectory } = await import('../../../client/user-directory.js');
    resetUserDirectory();
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  async function mountFromAgent(
    authorizingUserId: string,
    grant: string,
    showHeader = true
  ): Promise<ScionChatMessage> {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'build is green';
    el.sender = 'agent:builder';
    el.senderName = 'builder';
    el.fromAgent = true;
    el.showHeader = showHeader;
    el.authorizingUserId = authorizingUserId;
    el.delegationGrantId = grant;
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;
    return el;
  }

  function lineText(el: ScionChatMessage): string | undefined {
    return el.shadowRoot?.querySelector('.authorized-by')?.textContent?.trim();
  }

  it('shows the agent as sender and the issuer by display name', async () => {
    apiFetchMock.mockResolvedValue(found(alice));
    const el = await mountFromAgent('u-alice', 'grant-1');

    expect(el.shadowRoot?.querySelector('.sender-name')?.textContent).toContain('builder');
    await vi.waitFor(() => expect(lineText(el)).toBe('authorized by Alice Example'));
    const line = el.shadowRoot?.querySelector('.authorized-by');
    expect(line?.getAttribute('title')).toBe('via delegation grant-1');
    expect(apiFetchMock).toHaveBeenCalledTimes(1);
    expect(apiFetchMock.mock.calls[0]?.[0]).toBe('/api/v1/users/u-alice');
  });

  it('falls back to the email, then the ID', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(path === '/api/v1/users/u-bob' ? found(bob) : notFound)
    );
    const bobMsg = await mountFromAgent('u-bob', 'grant-2');
    await vi.waitFor(() => expect(lineText(bobMsg)).toBe('authorized by bob@example.com'));

    const goneMsg = await mountFromAgent('u-gone', 'grant-3');
    await vi.waitFor(() => expect(apiFetchMock).toHaveBeenCalledTimes(2));
    await Promise.resolve();
    await goneMsg.updateComplete;
    expect(lineText(goneMsg)).toBe('authorized by u-gone');
  });

  it('shows the ID when the lookup is forbidden or fails', async () => {
    apiFetchMock.mockImplementation((path: string) =>
      Promise.resolve(path === '/api/v1/users/u-denied' ? forbidden : serverError)
    );
    const denied = await mountFromAgent('u-denied', 'grant-4');
    const broken = await mountFromAgent('u-broken', 'grant-5');
    await vi.waitFor(() => expect(apiFetchMock).toHaveBeenCalledTimes(2));
    await Promise.resolve();
    await denied.updateComplete;
    await broken.updateComplete;

    expect(lineText(denied)).toBe('authorized by u-denied');
    expect(lineText(broken)).toBe('authorized by u-broken');
    expect(apiFetchMock.mock.calls.map((c) => c[0])).toEqual([
      '/api/v1/users/u-denied',
      '/api/v1/users/u-broken',
    ]);
  });

  it('shows the line on a grouped message with no header', async () => {
    apiFetchMock.mockResolvedValue(notFound);
    const el = await mountFromAgent('u-alice', '', false);

    expect(el.shadowRoot?.querySelector('.bubble-header')).toBeNull();
    expect(lineText(el)).toBe('authorized by u-alice');
    expect(el.shadowRoot?.querySelector('.authorized-by')?.hasAttribute('title')).toBe(false);
  });

  it('shows nothing and looks up no user on an ordinary message', async () => {
    const el = await mountFromAgent('', '');

    expect(el.shadowRoot?.querySelector('.sender-name')?.textContent).toContain('builder');
    expect(el.shadowRoot?.querySelector('.authorized-by')).toBeNull();
    expect(apiFetchMock).not.toHaveBeenCalled();
  });
});

// nc-delivery-unreachable: "Agent unreachable" replaces the generic "Failed"
// label when the primary agent could not receive the message at all, either
// via the machine-readable code (new sends) or the reason prefix (history
// rows sent before the code field existed).
describe('scion-chat-message delivery state', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  async function mountOutbound(props: Partial<ScionChatMessage>): Promise<ScionChatMessage> {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'hello';
    el.fromAgent = false;
    Object.assign(el, props);
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;
    return el;
  }

  function deliveryState(el: ScionChatMessage): Element | null | undefined {
    return el.shadowRoot?.querySelector('.delivery-state');
  }

  it('shows "Waking agent…" while a wake-and-send is in flight', async () => {
    const el = await mountOutbound({ dispatchState: 'waking' });
    const state = deliveryState(el);
    expect(state?.textContent).toContain('Waking agent');
    expect(state?.classList.contains('waking')).toBe(true);
  });

  it('shows "Agent unreachable" when dispatchFailureCode is agent_unreachable', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (suspended)',
      dispatchFailureCode: 'agent_unreachable',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Agent unreachable');
    expect(state?.classList.contains('failed')).toBe(true);
    const tooltip = el.shadowRoot?.querySelector('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe('Agent unreachable (suspended)');
  });

  it('falls back to matching the reason prefix for history rows without a code', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable',
      dispatchFailureCode: '',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Agent unreachable');
  });

  it('shows deleted-agent label and tooltip when reason ends in (deleted)', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (deleted)',
      dispatchFailureCode: 'agent_unreachable',
      routedTo: 'worker-1',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Not delivered — @worker-1 was deleted');
    expect(state?.classList.contains('failed')).toBe(true);
    const tooltip = el.shadowRoot?.querySelector('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe('Mention a live agent with @ to resend.');
  });

  it('shows deleted-agent label on history rows without a dispatchFailureCode', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (deleted)',
      dispatchFailureCode: '',
      routedTo: 'worker-2',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Not delivered — @worker-2 was deleted');
  });

  it('renders failed delivery state for other human viewers when sender is human', async () => {
    const el = await mountOutbound({
      fromAgent: true,
      senderIsAgent: false,
      sender: 'user:alice',
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (deleted)',
      dispatchFailureCode: 'agent_unreachable',
      routedTo: 'worker-1',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Not delivered — @worker-1 was deleted');
  });

  it('never renders failed delivery state on agent-sent messages', async () => {
    const byFlag = await mountOutbound({
      fromAgent: true,
      senderIsAgent: true,
      sender: 'agent:worker-1',
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (deleted)',
      dispatchFailureCode: 'agent_unreachable',
    });
    expect(deliveryState(byFlag)).toBeNull();

    const byPrefix = await mountOutbound({
      fromAgent: true,
      senderIsAgent: false,
      sender: 'agent:worker-1',
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (deleted)',
      dispatchFailureCode: 'agent_unreachable',
    });
    expect(deliveryState(byPrefix)).toBeNull();
  });

  it('keeps non-failed delivery states hidden for other human viewers', async () => {
    for (const dispatchState of ['dispatched', 'deferred', 'no_recipient', 'pending']) {
      const el = await mountOutbound({
        fromAgent: true,
        senderIsAgent: false,
        sender: 'user:alice',
        dispatchState,
      });
      expect(deliveryState(el)).toBeNull();
    }
  });

  it('keeps failed delivery state hidden on deleted messages for all viewers', async () => {
    const el = await mountOutbound({
      fromAgent: true,
      senderIsAgent: false,
      sender: 'user:alice',
      dispatchState: 'failed',
      dispatchFailureReason: 'Agent unreachable (deleted)',
      dispatchFailureCode: 'agent_unreachable',
      routedTo: 'worker-1',
      deletedAt: '2026-11-21T12:00:00Z',
    });
    expect(deliveryState(el)).toBeNull();
  });

  it('handles nullish sender and dispatchFailureReason safely on failed messages', async () => {
    const el = await mountOutbound({
      fromAgent: true,
      senderIsAgent: false,
      sender: undefined as unknown as string,
      dispatchState: 'failed',
      dispatchFailureReason: undefined as unknown as string,
      dispatchFailureCode: 'agent_unreachable',
    });
    const state = deliveryState(el);
    expect(state?.textContent).toContain('Agent unreachable');
  });

  it('keeps the generic "Failed" label for a non-unreachable dispatch error', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: "agent 'x' not found or not running",
      dispatchFailureCode: 'dispatch_error',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Failed');
    expect(state?.textContent).not.toContain('Agent unreachable');
  });

  it('keeps the generic "Failed" label when neither code nor reason indicate unreachable', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: "agent 'x' not found or not running",
      dispatchFailureCode: '',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Failed');
    expect(state?.textContent).not.toContain('Agent unreachable');
  });

  // ptone/scion#7405: pending-TTL expiry may represent an AC-3/AC-4 row that
  // was or may have been delivered; never claim "Failed".
  it('shows "Delivery unconfirmed" when dispatchFailureCode is delivery_unconfirmed', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'expired: stuck in pending state beyond TTL',
      dispatchFailureCode: 'delivery_unconfirmed',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Delivery unconfirmed');
    expect(state?.textContent).not.toContain('Failed');
    expect(state?.classList.contains('failed')).toBe(true);
    const tooltip = el.shadowRoot?.querySelector('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe(
      'Delivery unconfirmed: it may have been delivered; check before resending'
    );
  });

  it('falls back to matching the pending-TTL reason for history rows without a code', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'expired: stuck in pending state beyond TTL',
      dispatchFailureCode: '',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Delivery unconfirmed');
    expect(state?.textContent).not.toContain('Failed');
    const tooltip = el.shadowRoot?.querySelector('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe(
      'Delivery unconfirmed: it may have been delivered; check before resending'
    );
  });

  // ptone/scion#8678: unknown-outcome finalization (#5058 / #8667) records
  // dispatch_failure_reason "dispatch outcome unknown"; render the same
  // "Delivery unconfirmed" badge and tooltip rather than generic "Failed".
  it('shows "Delivery unconfirmed" when dispatchFailureReason is dispatch outcome unknown', async () => {
    const el = await mountOutbound({
      dispatchState: 'failed',
      dispatchFailureReason: 'dispatch outcome unknown',
      dispatchFailureCode: '',
    });

    const state = deliveryState(el);
    expect(state?.textContent).toContain('Delivery unconfirmed');
    expect(state?.textContent).not.toContain('Failed');
    expect(state?.classList.contains('failed')).toBe(true);
    const tooltip = el.shadowRoot?.querySelector('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe(
      'Delivery unconfirmed: it may have been delivered; check before resending'
    );
  });

  // ptone/scion#10322: exec-path partial delivery (unconfirmed) renders a
  // warning-toned "Unconfirmed" badge so live SSE partial updates stay visible.
  it('shows "Unconfirmed" for dispatchState=partial', async () => {
    const el = await mountOutbound({
      dispatchState: 'partial',
    });

    const state = deliveryState(el);
    expect(state).toBeTruthy();
    expect(state?.classList.contains('partial')).toBe(true);
    expect(state?.textContent?.trim()).toBe('Unconfirmed');
    const tooltip = el.shadowRoot?.querySelector('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toBe('Delivery unconfirmed: check before resending');
  });

  // ptone/scion#4480: a dispatched message was accepted by the agent's
  // runtime, not confirmed read, so the receipt never claims "Delivered".
  it('shows "Accepted" for dispatchState=dispatched', async () => {
    const el = await mountOutbound({
      dispatchState: 'dispatched',
    });

    const state = deliveryState(el);
    expect(state).toBeTruthy();
    expect(state?.classList.contains('dispatched')).toBe(true);
    expect(state?.textContent?.trim()).toBe('Accepted');
    expect(state?.textContent).not.toContain('Delivered');
  });

  // ptone/scion#9015: auto-resume progression renders "Resuming agent…"
  // followed by "Sending…" and plain "Accepted" (no ellipsis).
  it('shows "Resuming agent…" for dispatchState=resuming and "Sending…" for dispatchState=pending', async () => {
    const resumingEl = await mountOutbound({
      dispatchState: 'resuming',
    });
    const resumingState = deliveryState(resumingEl);
    expect(resumingState).toBeTruthy();
    expect(resumingState?.classList.contains('resuming')).toBe(true);
    expect(resumingState?.textContent?.trim()).toBe('Resuming agent…');
    expect(resumingState?.querySelector('sl-icon')?.getAttribute('name')).toBe('hourglass-split');

    const pendingEl = await mountOutbound({
      dispatchState: 'pending',
    });
    const pendingState = deliveryState(pendingEl);
    expect(pendingState).toBeTruthy();
    expect(pendingState?.classList.contains('pending')).toBe(true);
    expect(pendingState?.textContent?.trim()).toBe('Sending…');
    expect(pendingState?.querySelector('sl-icon')?.getAttribute('name')).toBe('clock');
  });

  // ptone/scion#9015 (M2): co-members receive the pre-dispatch pending echo so
  // the message appears promptly, but someone else's message (fromAgent=true
  // in v2) must never render a visible "Sending…" status.
  it('does not render dispatchState=pending on another member message', async () => {
    const el = await mountOutbound({
      fromAgent: true,
      senderIsAgent: false,
      sender: 'user:alice@example.com',
      dispatchState: 'pending',
    });
    expect(deliveryState(el)).toBeNull();
  });

  // ptone/scion#9015: once the broker confirms session injection succeeded,
  // the receipt moves to "Delivered", and "Seen" still takes precedence once read.
  it('shows "Delivered" for dispatchState=delivered and "Seen" when read', async () => {
    const el = await mountOutbound({
      dispatchState: 'delivered',
    });

    const state = deliveryState(el);
    expect(state).toBeTruthy();
    expect(state?.classList.contains('delivered')).toBe(true);
    expect(state?.textContent).toContain('Delivered');
    expect(state?.querySelector('sl-icon')?.getAttribute('name')).toBe('check2');

    el.seen = true;
    await el.updateComplete;
    const seenState = deliveryState(el);
    expect(seenState?.classList.contains('seen')).toBe(true);
    expect(seenState?.textContent).toContain('Seen');
    expect(seenState?.querySelector('sl-icon')?.getAttribute('name')).toBe('check2-all');
  });

  // F5 (p2a-r2 review): design agent-reincarnate §3.7 — a message to a
  // migrating agent must show a receipt distinct from both "Accepted" and
  // "Failed", telling the sender it was saved for catch-up.
  it('shows a distinct "Deferred" indicator for dispatchState=deferred', async () => {
    const el = await mountOutbound({
      dispatchState: 'deferred',
    });

    const state = deliveryState(el);
    expect(state).toBeTruthy();
    expect(state?.classList.contains('deferred')).toBe(true);
    expect(state?.classList.contains('failed')).toBe(false);
    expect(state?.textContent).toContain('Deferred');
    expect(state?.textContent).toContain('reincarnating');
    const icon = state?.querySelector('sl-icon');
    expect(icon?.getAttribute('name')).toBe('pause-circle');
  });

  // ptone/scion#10525 (OQ2): comment-free decision confirmations stored with
  // dispatchState=not_applicable must not show an "Accepted" or other delivery badge.
  it('renders no delivery badge for dispatchState=not_applicable', async () => {
    const el = await mountOutbound({
      dispatchState: 'not_applicable',
      interruptDowngraded: true,
    });

    expect(deliveryState(el)).toBeNull();
    expect(el.shadowRoot?.textContent).not.toContain('Accepted');
  });

  it('shows a "Not delivered to any agent" hint for dispatchState=no_recipient', async () => {
    const el = await mountOutbound({
      dispatchState: 'no_recipient',
    });

    const state = deliveryState(el);
    expect(state).toBeTruthy();
    expect(state?.classList.contains('no-recipient')).toBe(true);
    expect(state?.classList.contains('no-recipient-subtle')).toBe(false);
    expect(state?.classList.contains('dispatched')).toBe(false);
    expect(state?.textContent).toContain('Not delivered to any agent');
    expect(state?.textContent).toContain('mention an agent');
    const icon = state?.querySelector('sl-icon');
    expect(icon?.getAttribute('name')).toBe('info-circle');
  });

  it('suppresses the inline notice and renders a subtle icon + tooltip when suppressNoRecipientNotice is true', async () => {
    const el = await mountOutbound({
      dispatchState: 'no_recipient',
      suppressNoRecipientNotice: true,
    });

    const state = deliveryState(el);
    expect(state).toBeTruthy();
    expect(state?.classList.contains('no-recipient')).toBe(true);
    expect(state?.classList.contains('no-recipient-subtle')).toBe(true);
    expect(state?.textContent?.trim()).toBe('');
    expect(state?.getAttribute('role')).toBe('status');
    expect(state?.getAttribute('aria-label')).toContain('Not delivered to any agent');

    const icon = state?.querySelector('sl-icon');
    expect(icon?.getAttribute('name')).toBe('info-circle');
    expect(icon?.getAttribute('aria-hidden')).toBe('true');

    const tooltip = state?.closest('sl-tooltip');
    expect(tooltip?.getAttribute('content')).toContain('Not delivered to any agent');
    expect(tooltip?.getAttribute('content')).toContain('mention an agent');
  });
});

declare global {
  interface Window {
    __SCION_FEATURES__?: Record<string, boolean>;
  }
}

describe('scion-chat-message gs:// linkification', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
  });

  /**
   * `senderIsAgent` defaults to `fromAgent` for every existing call site,
   * where the two coincide (either both true, an agent's own message, or
   * both false, the viewer's own message). A caller wanting to test the
   * distinction directly — v2's "not me" `fromAgent` layout heuristic vs.
   * the real sender kind gs:// linkification must gate on — passes it
   * explicitly.
   */
  async function mountGcs(
    body: string,
    fromAgent: boolean,
    senderIsAgent: boolean = fromAgent
  ): Promise<ScionChatMessage> {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = body;
    el.fromAgent = fromAgent;
    el.senderIsAgent = senderIsAgent;
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;
    return el;
  }

  function gcsLinks(el: ScionChatMessage): HTMLElement[] {
    return Array.from(el.shadowRoot?.querySelectorAll('.md-content .gcs-link') ?? []);
  }

  it('links a gs:// URI in an agent message', async () => {
    const el = await mountGcs('see gs://bkt/dir/file.md', true);
    const links = gcsLinks(el);
    expect(links).toHaveLength(1);
    expect(links[0].dataset.gcsUri).toBe('gs://bkt/dir/file.md');
    expect(links[0].classList.contains('entity-link')).toBe(true);
  });

  it('links the cross-project-exchange URI as a single gcs link and no path link', async () => {
    const el = await mountGcs('gs://scion-xproject-exchange/workspace-volumes/dev-brief.md', true);
    expect(gcsLinks(el)).toHaveLength(1);
    expect(el.shadowRoot?.querySelectorAll('.md-content .path-link')).toHaveLength(0);
    expect(gcsLinks(el)[0].dataset.gcsUri).toBe(
      'gs://scion-xproject-exchange/workspace-volumes/dev-brief.md'
    );
  });

  it('links a gs:// URI inside inline code', async () => {
    const el = await mountGcs('run `gs://bkt/o.txt` now', true);
    expect(gcsLinks(el)).toHaveLength(1);
  });

  it('does not link inside a fenced code block', async () => {
    const el = await mountGcs('```\ngs://bkt/o.txt\n```', true);
    expect(gcsLinks(el)).toHaveLength(0);
  });

  it('does not link a directory-like trailing slash', async () => {
    const el = await mountGcs('gs://bkt/dir/', true);
    expect(gcsLinks(el)).toHaveLength(0);
  });

  it('does not link a scheme-prefixed non-match', async () => {
    const el = await mountGcs('xgs://bkt/o', true);
    expect(gcsLinks(el)).toHaveLength(0);
  });

  it('does not link the same text in a user-sent message', async () => {
    const el = await mountGcs('gs://bkt/dir/file.md', false);
    expect(gcsLinks(el)).toHaveLength(0);
  });

  it('does not link another user\'s message even when v2 renders it as "not me" (fromAgent=true)', async () => {
    // v2's fromAgent means "not the viewer" for layout — true for both an
    // agent's message and another user's message in the same topic.
    // Linkification must gate on the real sender kind, not that heuristic.
    const el = await mountGcs('gs://bkt/dir/file.md', true, false);
    expect(gcsLinks(el)).toHaveLength(0);
  });

  it('links an agent message rendered the same way (fromAgent=true, senderIsAgent=true) as the positive control', async () => {
    const el = await mountGcs('gs://bkt/dir/file.md', true, true);
    expect(gcsLinks(el)).toHaveLength(1);
  });

  it('links a gs:// URI at the very start of the body', async () => {
    const el = await mountGcs('gs://bkt/o.txt leads the message', true);
    expect(gcsLinks(el)).toHaveLength(1);
  });

  it('produces no extra attributes or elements for a hostile name (quote/onmouseover)', async () => {
    const el = await mountGcs('gs://bkt/a"onmouseover=alert(1)', true);
    const links = gcsLinks(el);
    // The regex stops the object capture before the quote, so the link
    // that renders is for "a", not the full hostile string, and no
    // onmouseover attribute or handler is ever created.
    expect(links).toHaveLength(1);
    expect(links[0].dataset.gcsUri).toBe('gs://bkt/a');
    expect(links[0].getAttribute('onmouseover')).toBeNull();
  });

  // A hostile `<img>`/`<script>` name needs the real sanitizing renderer
  // (marked + DOMPurify) to HTML-escape the raw `<`/`>` before this pass
  // ever sees them; this file's markdown mock renders raw markdown into
  // `<p>` without that escaping, so it cannot validly exercise this case.
  // Covered instead by chat-file-links.test.ts's regex-boundary unit test
  // (the object capture stops before `<`) and by the real-Chromium spec in
  // web/e2e/chat-file-preview/.

  it('emits a composed gcs-link-click event with bucket, object, name and messageId', async () => {
    const el = await mountGcs('gs://bkt/dir/report.md', true);
    el.messageId = 'msg-123';

    let detail: { bucket: string; object: string; name: string; messageId: string } | undefined;
    document.addEventListener('gcs-link-click', (e) => {
      detail = (e as CustomEvent).detail;
    });

    const link = gcsLinks(el)[0];
    link.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(detail).toEqual({
      bucket: 'bkt',
      object: 'dir/report.md',
      name: 'report.md',
      messageId: 'msg-123',
    });
  });

  it('gives gs:// links a "#" href and keeps the click on the page', async () => {
    const el = await mountGcs('gs://bkt/dir/report.md', true);
    const link = gcsLinks(el)[0];
    // Positive control: the link exists, so the href check is not vacuous.
    expect(link).toBeDefined();
    expect(link.getAttribute('href')).toBe('#');

    const click = new MouseEvent('click', { bubbles: true, composed: true, cancelable: true });
    link.dispatchEvent(click);
    expect(click.defaultPrevented).toBe(true);
  });

  it('keeps a middle-click on a gs:// link from opening a tab', async () => {
    const el = await mountGcs(
      'gs://bkt/dir/report.md and [the docs](https://example.com/docs)',
      true
    );
    const link = gcsLinks(el)[0];
    expect(link).toBeDefined();
    const aux = new MouseEvent('auxclick', {
      bubbles: true,
      composed: true,
      cancelable: true,
      button: 1,
    });
    link.dispatchEvent(aux);
    expect(aux.defaultPrevented).toBe(true);

    // Positive control: a middle-click on an ordinary external link is left alone.
    const external = el.shadowRoot?.querySelector<HTMLAnchorElement>(
      '.md-content a[href="https://example.com/docs"]'
    );
    expect(external).toBeTruthy();
    const externalAux = new MouseEvent('auxclick', {
      bubbles: true,
      composed: true,
      cancelable: true,
      button: 1,
    });
    external?.dispatchEvent(externalAux);
    expect(externalAux.defaultPrevented).toBe(false);
  });

  it('gs:// link wins leftmost over an embedded /workspace path, with no path-link inside it', async () => {
    const el = await mountGcs('gs://bkt/workspace/x.md', true);
    expect(gcsLinks(el)).toHaveLength(1);
    expect(el.shadowRoot?.querySelectorAll('.md-content .path-link')).toHaveLength(0);
  });

  it('does not dispatch when data-gcs-uri is present but empty', async () => {
    const el = await mountGcs('gs://bkt/o.txt', true);
    const link = gcsLinks(el)[0];
    link.setAttribute('data-gcs-uri', '');

    let dispatched = false;
    document.addEventListener('gcs-link-click', () => {
      dispatched = true;
    });
    link.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(dispatched).toBe(false);
  });

  it('does not dispatch when data-gcs-uri fails to parse', async () => {
    const el = await mountGcs('gs://bkt/o.txt', true);
    const link = gcsLinks(el)[0];
    link.setAttribute('data-gcs-uri', 'not-a-valid-uri');

    let dispatched = false;
    document.addEventListener('gcs-link-click', () => {
      dispatched = true;
    });
    link.dispatchEvent(new MouseEvent('click', { bubbles: true, composed: true }));

    expect(dispatched).toBe(false);
  });

  function ghRefLinksIn(el: ScionChatMessage): HTMLAnchorElement[] {
    return Array.from(
      el.shadowRoot?.querySelectorAll('.md-content .gh-ref-link') ?? []
    ) as HTMLAnchorElement[];
  }

  // Interplay with the separate GitHub shortform-ref pass (styleGithubRefs,
  // applied after styleEntityLinks in renderContent): a fragment-shaped
  // gs:// tail must not become a gcs-link AND then also feed a GitHub ref
  // match, or vice versa.
  //
  // An extracted object immediately followed by `#` is VOID — no link at
  // all, not a link truncated at the boundary — whenever a further
  // non-whitespace character follows, exactly like the existing `a#frag`
  // parity vector (chat-file-links.test.ts / pkg/hub/gcs_link_test.go, both
  // `linked: false`). `o/r` followed by `#1` is that same shape, so the
  // actual behaviour is zero `.gcs-link` elements here, not one truncated
  // at `/r` with `#1` left as plain trailing text.
  //
  // With no gcs-link produced, styleGithubRefs runs on the entirely
  // untouched raw text next. It does not match here either, independent of
  // the gcs pass: GITHUB_REF_REGEX's leading boundary group rejects a
  // preceding `/`, and both `o` (preceded by the bucket's own `/`) and `r`
  // (preceded by `/` after `o`) are only ever reachable with a `/` right
  // before them — the same rule already pinned by the "does not link the
  // tail of a longer slash-separated path" case above for `a/b/c#12`.
  //
  // One further consequence worth noting: a cross-feature collision where
  // the GitHub-ref pass reaches inside an existing gcs `<a>` and re-links
  // its `#<number>` tail cannot arise from this vector shape at all — the
  // continuation rule voids any gcs extraction at a `#` followed by a digit
  // (or any other non-whitespace character), so a *successful* gcs-link can
  // never itself display a trailing `#<number>` for GITHUB_REF_REGEX to even
  // attempt matching against. The gh pass's existing `<a>`-skip
  // (GITHUB_REF_SKIP_REGION) still exists as a general safeguard for other
  // shapes (e.g. an object that merely resembles `owner/repo` with no `#` at
  // all), but it is not what makes this particular case produce zero links
  // — the void rule alone already does.
  it('produces neither a gcs-link nor a GitHub-ref link for a gs:// URI with a fragment-continuation digit tail', async () => {
    const el = await mountGcs('see gs://bkt/o/r#1 for details', true);
    expect(gcsLinks(el)).toHaveLength(0);
    expect(ghRefLinksIn(el)).toHaveLength(0);
    // The raw, unlinked text survives verbatim — proof this is "no link
    // produced", not "linked then silently dropped by some other guard".
    expect(el.shadowRoot?.querySelector('.md-content')?.textContent).toContain(
      'see gs://bkt/o/r#1 for details'
    );
  });

  it('positive control: a GitHub ref elsewhere in the same body still becomes a link, proving the absence above is specific to the gs:// URI, not a global GitHub-ref failure', async () => {
    const el = await mountGcs('see gs://bkt/o/r#1 and also ptone/scion#2217', true);
    expect(gcsLinks(el)).toHaveLength(0);
    const links = ghRefLinksIn(el);
    expect(links).toHaveLength(1);
    expect(links[0].textContent).toBe('ptone/scion#2217');
  });
});

// Review round 2, R2-3: AC4 ("sees native chat timestamps in Tokyo time,
// with a zone label") was implemented (R1-3) but had no test pinning it.
describe('scion-chat-message zone label (AC4, review R2-3)', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  afterEach(() => {
    document.body.innerHTML = '';
    setPreferredTimeZone('');
  });

  it('renders the preferred-zone time and a title with the full instant and zone', async () => {
    setPreferredTimeZone('Asia/Tokyo');
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'hello';
    el.fromAgent = true;
    el.timestamp = '2026-09-23T15:00:00Z'; // -> 2026-09-24T00:00 JST
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    const timeEl = el.shadowRoot?.querySelector('.msg-time');
    expect(timeEl?.textContent).toBe('00:00');
    expect(timeEl?.getAttribute('title')).toBe('Sep 24, 2026, 00:00 (Asia/Tokyo)');
  });

  // Review R2-1: a message already mounted (e.g. before /auth/me resolves,
  // or before a later preference change) must not stay stuck in the
  // browser zone — DisplayZoneController re-renders it.
  it('re-renders in the new zone after a mounted message outlives a preference change', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'hello';
    el.fromAgent = true;
    el.timestamp = '2026-09-23T15:00:00Z';
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.msg-time')?.textContent).toBe('15:00'); // UTC (Auto)

    setPreferredTimeZone('Asia/Tokyo');
    await el.updateComplete;

    const timeEl = el.shadowRoot?.querySelector('.msg-time');
    expect(timeEl?.textContent).toBe('00:00');
    expect(timeEl?.getAttribute('title')).toBe('Sep 24, 2026, 00:00 (Asia/Tokyo)');
  });
});

describe('scion-chat-message wide tables', () => {
  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('wraps each table in a named, keyboard-reachable sideways scroller, once', async () => {
    const el = await mount(
      '<table><tr><td>a</td></tr></table><table><caption> Agents </caption><tr><td>b</td></tr></table>'
    );
    const wrappers = Array.from(
      el.shadowRoot?.querySelectorAll<HTMLElement>('.md-content .md-table-scroll') ?? []
    );
    expect(wrappers).toHaveLength(2);
    for (const w of wrappers) {
      expect(w.firstElementChild?.tagName).toBe('TABLE');
      expect(w.tabIndex).toBe(0);
      expect(w.getAttribute('role')).toBe('region');
    }
    expect(wrappers.map((w) => w.getAttribute('aria-label'))).toEqual(['Table', 'Agents']);

    // A re-render of the same content does not wrap twice.
    el.requestUpdate();
    await el.updateComplete;
    expect(el.shadowRoot?.querySelectorAll('.md-table-scroll .md-table-scroll')).toHaveLength(0);
  });
});

const { imageThumbStyle, knownImageSize } = await import('./chat-message.js');

describe('inline image thumbnail box', () => {
  const ref = (id: string, extra: { width?: number; height?: number } = {}) => ({
    id,
    name: `${id}.png`,
    mime: 'image/png',
    size: 10,
    ...extra,
  });

  it('reserves the whole thumbnail box while the size is unknown', () => {
    expect(knownImageSize(ref('unknown'))).toBeNull();
    expect(imageThumbStyle(null)).toEqual({
      width: '320px',
      aspectRatio: '320 / 240',
    });
  });

  it('scales a large image down into the thumbnail box, keeping its ratio', () => {
    // Width-bound: 1200x500 fits at 320 wide.
    expect(imageThumbStyle({ width: 1200, height: 500 })).toEqual({
      width: '320px',
      aspectRatio: '1200 / 500',
    });
    // Height-bound: 600x900 fits at 240 tall, so 160 wide.
    expect(imageThumbStyle({ width: 600, height: 900 })).toEqual({
      width: '160px',
      aspectRatio: '600 / 900',
    });
  });

  it('never enlarges a small image', () => {
    expect(imageThumbStyle({ width: 40, height: 30 })).toEqual({
      width: '40px',
      aspectRatio: '40 / 30',
    });
  });

  it('takes a size only from the server, never from an earlier load', () => {
    expect(knownImageSize(ref('sent', { width: 800, height: 600 }))).toEqual({
      width: 800,
      height: 600,
    });
    expect(knownImageSize(ref('broken', { width: 0, height: 0 }))).toBeNull();
  });
});

describe('scion-chat-message attachment-only (ptone/scion#6146)', () => {
  async function mountWith(
    body: string,
    attachments: string[],
    deletedAt = ''
  ): Promise<ScionChatMessage> {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = body;
    el.attachments = attachments;
    el.deletedAt = deletedAt;
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;
    return el;
  }

  afterEach(() => {
    document.body.innerHTML = '';
  });

  it('renders the attachments without an empty text bubble', async () => {
    const el = await mountWith('', ['/scratch/shot.png']);
    expect(el.shadowRoot?.querySelector('.bubble-content')).toBeNull();
    const chip = el.shadowRoot?.querySelector('.attachments .attachment-chip');
    expect(chip?.textContent).toContain('shot.png');
  });

  it('keeps the text bubble for a message with text and attachments', async () => {
    const el = await mountWith('see this', ['/scratch/shot.png']);
    expect(el.shadowRoot?.querySelector('.bubble-content')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('.attachments')).not.toBeNull();
  });

  it('still shows a deleted message as deleted', async () => {
    const el = await mountWith('', ['/scratch/shot.png'], '2026-10-24T00:00:00Z');
    expect(el.shadowRoot?.querySelector('.deleted-message')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('.attachments')).toBeNull();
  });
});

describe('scion-chat-message reply preview', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
  });

  it('renders an available preview with the sender and jumps to the quoted message', async () => {
    const el = await mount('reply');
    el.replyPreview = { messageId: 'parent-1', senderName: 'Alice', content: 'original' };
    await el.updateComplete;
    const quote = el.shadowRoot?.querySelector<HTMLElement>('.reply-preview');
    expect(quote).not.toBeNull();
    expect(quote?.classList.contains('unavailable')).toBe(false);
    expect(quote?.querySelector('.reply-sender')?.textContent).toBe('Alice');

    const onJump = vi.fn();
    el.addEventListener('scroll-to-message', onJump);
    quote?.click();
    expect(onJump).toHaveBeenCalledTimes(1);
    expect((onJump.mock.calls[0][0] as CustomEvent).detail).toEqual({ messageId: 'parent-1' });
  });

  it('renders an unavailable preview as a muted quote with no sender and no jump', async () => {
    const el = await mount('reply');
    el.replyPreview = {
      messageId: 'gone-1',
      senderName: '',
      content: '[no longer available]',
      unavailable: true,
    };
    await el.updateComplete;
    const quote = el.shadowRoot?.querySelector<HTMLElement>('.reply-preview');
    expect(quote?.classList.contains('unavailable')).toBe(true);
    expect(quote?.querySelector('.reply-sender')).toBeNull();
    expect(quote?.querySelector('.reply-content')?.textContent).toBe('[no longer available]');

    const onJump = vi.fn();
    el.addEventListener('scroll-to-message', onJump);
    quote?.click();
    expect(onJump).not.toHaveBeenCalled();
  });
});

describe('scion-chat-message More actions dots (ptone/scion#6556)', () => {
  interface CssBlock {
    prelude: string;
    body: string;
  }

  /** Split CSS text into its blocks at one nesting level: `prelude { body }`. */
  function cssBlocks(css: string): CssBlock[] {
    const blocks: CssBlock[] = [];
    const text = css.replace(/\/\*[\s\S]*?\*\//g, '');
    let start = 0;
    let i = 0;
    while (i < text.length) {
      if (text[i] !== '{') {
        i++;
        continue;
      }
      let depth = 1;
      let j = i + 1;
      while (j < text.length && depth > 0) {
        if (text[j] === '{') depth++;
        else if (text[j] === '}') depth--;
        j++;
      }
      blocks.push({
        prelude: text.slice(start, i).replace(/\s+/g, ' ').trim(),
        body: text.slice(i + 1, j - 1),
      });
      start = i = j;
    }
    return blocks;
  }

  /** The merged declarations of every rule in `blocks` whose selector list has `selector`. */
  function declarationsFor(blocks: CssBlock[], selector: string): Record<string, string> {
    const decls: Record<string, string> = {};
    for (const block of blocks) {
      if (!block.prelude.split(',').some((sel) => sel.trim() === selector)) continue;
      for (const decl of block.body.split(';')) {
        const colon = decl.indexOf(':');
        if (colon < 0) continue;
        decls[decl.slice(0, colon).trim()] = decl
          .slice(colon + 1)
          .replace(/\s+/g, ' ')
          .trim();
      }
    }
    return decls;
  }

  function componentCss(): string {
    const Msg = customElements.get('scion-chat-message') as unknown as {
      styles: { cssText: string } | { cssText: string }[];
    };
    return [Msg.styles]
      .flat()
      .map((s) => s.cssText)
      .join('\n');
  }

  const rem = (v: string | undefined): number => {
    const m = /^(-?[\d.]+)rem$/.exec(v ?? '');
    if (!m) throw new Error(`not a rem length: ${v}`);
    return Number(m[1]);
  };

  async function mountActions(props: Partial<ScionChatMessage>): Promise<ScionChatMessage> {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    Object.assign(el, { senderName: 'Alice', timestamp: '2026-10-24T09:05:00Z' }, props, {
      actionsEnabled: true,
    });
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;
    return el;
  }

  afterEach(() => {
    document.body.innerHTML = '';
  });

  for (const fromAgent of [false, true]) {
    it(`sits inside the text bubble, in its reserved corner (${fromAgent ? "someone else's" : 'own'} message)`, async () => {
      const el = await mountActions({ body: 'hello', fromAgent });
      const button = el.actionsButton!;
      expect(button).not.toBeNull();
      const content = button.parentElement!;
      expect(content.classList.contains('bubble-content')).toBe(true);
      expect(content.classList.contains('has-actions')).toBe(true);
      // The text is a sibling of the button, never inside it.
      expect(content.querySelector('.md-content')?.textContent).toContain('hello');
      expect(button.textContent?.trim()).toBe('');
    });
  }

  it('keeps the exact accessible label and the menu semantics', async () => {
    const el = await mountActions({ body: 'hello', fromAgent: true, showHeader: true });
    const button = el.actionsButton!;
    const time = el.shadowRoot!.querySelector('.msg-time')?.textContent?.trim();
    expect(time).toBeTruthy();
    expect(button.getAttribute('aria-label')).toBe(`More actions, message from Alice, ${time}`);
    expect(button.getAttribute('aria-haspopup')).toBe('menu');
    expect(button.getAttribute('aria-expanded')).toBe('false');
    expect(button.querySelector('sl-icon')?.getAttribute('name')).toBe('three-dots-vertical');
  });

  it('keeps the usage hint out of the text bubble', async () => {
    const el = await mountActions({ body: 'hello', actionsTabIndex: 0 });
    const help = el.shadowRoot!.getElementById('actions-help')!;
    expect(help).not.toBeNull();
    expect(el.actionsButton!.getAttribute('aria-describedby')).toBe('actions-help');
    expect(help.closest('.bubble-content')).toBeNull();
    expect(el.shadowRoot!.querySelector('.bubble-content')?.textContent).not.toContain('arrows');
  });

  it('sits in the deleted-message bubble too', async () => {
    const el = await mountActions({ body: 'gone', deletedAt: '2026-10-24T10:00:00Z' });
    const content = el.actionsButton!.parentElement!;
    expect(content.classList.contains('bubble-content')).toBe(true);
    expect(content.querySelector('.deleted-message')).not.toBeNull();
  });

  it('reserves a corner beside the attachments of an attachment-only message', async () => {
    const el = await mountActions({ body: '', attachments: ['/scratch/shot.png'] });
    expect(el.shadowRoot!.querySelector('.bubble-content')).toBeNull();
    const button = el.actionsButton!;
    expect(button.parentElement!.classList.contains('bubble')).toBe(true);
    expect(button.parentElement!.classList.contains('actions-corner')).toBe(true);
    expect(button.closest('.attachments')).toBeNull();
  });

  it('reserves no corner while the button is off', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'hello';
    el.attachments = [];
    document.body.appendChild(el);
    await el.updateComplete;
    expect(el.actionsButton).toBeNull();
    expect(el.shadowRoot!.querySelector('.has-actions, .actions-corner')).toBeNull();
  });

  it('is always visible: no hover reveal, and nothing hides it on touch (hover: none)', () => {
    const css = componentCss();
    const top = cssBlocks(css);
    const button = declarationsFor(top, '.msg-actions');
    expect(button.opacity).toBeUndefined();
    expect(button.display).not.toBe('none');
    expect(button.visibility).toBeUndefined();
    // No rule anywhere, media queries included, hides or fades the button.
    const allBlocks = top.flatMap((b) => (b.prelude.startsWith('@') ? cssBlocks(b.body) : [b]));
    for (const b of allBlocks.filter((b) => b.prelude.includes('.msg-actions'))) {
      expect(b.body, b.prelude).not.toMatch(/opacity|display\s*:\s*none|visibility/);
    }
    const hoverNone = top.filter((b) => /^@media\s*\(\s*hover\s*:\s*none\s*\)/.test(b.prelude));
    for (const b of hoverNone) expect(b.body).not.toContain('msg-actions');
  });

  it('is bare dots with a touch target of at least 24px, in theme colours', () => {
    const button = declarationsFor(cssBlocks(componentCss()), '.msg-actions');
    expect(button.border).toBe('none');
    expect(button.background).toBe('none');
    expect(rem(button.width) * 16).toBeGreaterThanOrEqual(24);
    expect(rem(button.height) * 16).toBeGreaterThanOrEqual(24);
    expect(button.color).toMatch(/^var\(--scion-/);
  });

  it('stays outside the text box: the bubble reserves the whole corner column', () => {
    const top = cssBlocks(componentCss());
    const button = declarationsFor(top, '.msg-actions');
    for (const sel of ['.bubble-content.has-actions', '.bubble.actions-corner']) {
      const reserve = declarationsFor(top, sel);
      expect(reserve.position, sel).toBe('relative');
      if (sel === '.bubble.actions-corner') expect(reserve['box-sizing'], sel).toBe('border-box');
      expect(rem(reserve['padding-right']), sel).toBeGreaterThanOrEqual(
        rem(button.right) + rem(button.width)
      );
    }
  });

  it('shows a focus ring for keyboard focus only', () => {
    const top = cssBlocks(componentCss());
    expect(declarationsFor(top, '.msg-actions:focus').outline).toBe('none');
    expect(declarationsFor(top, '.msg-actions:focus-visible').outline).toMatch(
      /^2px solid var\(--scion-primary/
    );
  });
});

describe('scion-chat-message code block copy (ptone/scion#7555)', () => {
  const originalClipboard = Object.getOwnPropertyDescriptor(navigator, 'clipboard');

  function setClipboard(value: unknown): void {
    Object.defineProperty(navigator, 'clipboard', { value, configurable: true });
  }

  beforeEach(() => {
    document.body.innerHTML = '';
    vi.mocked(showToast).mockClear();
  });

  afterEach(() => {
    if (originalClipboard) Object.defineProperty(navigator, 'clipboard', originalClipboard);
    else delete (navigator as unknown as Record<string, unknown>).clipboard;
    document.body.innerHTML = '';
  });

  async function copyButton(): Promise<HTMLButtonElement> {
    const el = await mount('run ```make fixture``` now');
    let btn: HTMLButtonElement | null = null;
    await vi.waitFor(() => {
      btn = el.shadowRoot!.querySelector<HTMLButtonElement>('.md-content .md-pre-wrap .copy-btn');
      expect(btn).not.toBeNull();
    });
    return btn!;
  }

  it('wraps <pre> in .md-pre-wrap with .copy-btn as a sibling', async () => {
    const btn = await copyButton();
    const wrap = btn.parentElement;
    expect(wrap?.classList.contains('md-pre-wrap')).toBe(true);
    expect(wrap?.querySelector('pre')).not.toBeNull();
    expect(wrap?.querySelector('pre .copy-btn')).toBeNull();
  });

  it('copies the code and shows "Copied!" on the button, with no toast', async () => {
    const writeText = vi.fn().mockResolvedValue(undefined);
    setClipboard({ writeText });
    const btn = await copyButton();
    btn.click();
    await vi.waitFor(() => expect(btn.textContent).toBe('Copied!'));
    expect(writeText).toHaveBeenCalledWith('make fixture');
    expect(showToast).not.toHaveBeenCalled();
  });

  it('shows "Could not copy" and keeps the button label when the clipboard is unavailable', async () => {
    setClipboard(undefined);
    const btn = await copyButton();
    expect(() => btn.click()).not.toThrow();
    await vi.waitFor(() => expect(showToast).toHaveBeenCalledWith('Could not copy', 'danger'));
    expect(showToast).toHaveBeenCalledTimes(1);
    expect(btn.textContent).toBe('Copy');
  });

  it('shows "Could not copy" and keeps the button label when the write is rejected', async () => {
    const writeText = vi.fn().mockRejectedValue(new Error('denied'));
    setClipboard({ writeText });
    const btn = await copyButton();
    btn.click();
    await vi.waitFor(() => expect(showToast).toHaveBeenCalledWith('Could not copy', 'danger'));
    expect(writeText).toHaveBeenCalledWith('make fixture');
    expect(showToast).toHaveBeenCalledTimes(1);
    expect(btn.textContent).toBe('Copy');
  });
});

describe('scion-chat-message hub-only images', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
    apiFetchMock.mockReset();
    renderFragmentSpy.mockReset();
    vi.stubGlobal('IntersectionObserver', undefined);
  });

  afterEach(() => {
    vi.unstubAllGlobals();
    document.body.innerHTML = '';
  });

  it('passes sameOriginImagesOnly: true and breaks: false for user messages', async () => {
    await mount('Hello ![ext](https://elsewhere.example/a.png)');
    expect(renderFragmentSpy).toHaveBeenCalledWith(
      'Hello ![ext](https://elsewhere.example/a.png)',
      { sameOriginImagesOnly: true, breaks: false, allowScionArtifactLinks: true }
    );
  });

  it('passes breaks: true when senderIsAgent is true and re-renders when toggled', async () => {
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = '- Status: done\n**Next:** open PR';
    el.senderIsAgent = true;
    document.body.appendChild(el);
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    expect(renderFragmentSpy).toHaveBeenCalledWith('- Status: done\n**Next:** open PR', {
      sameOriginImagesOnly: true,
      breaks: true,
      allowScionArtifactLinks: true,
    });

    renderFragmentSpy.mockReset();
    el.senderIsAgent = false;
    await el.updateComplete;
    await Promise.resolve();
    await el.updateComplete;

    expect(renderFragmentSpy).toHaveBeenCalledWith('- Status: done\n**Next:** open PR', {
      sameOriginImagesOnly: true,
      breaks: false,
      allowScionArtifactLinks: true,
    });
  });

  it('passes same-origin-images to scion-markdown-preview for inline markdown attachments', async () => {
    apiFetchMock.mockResolvedValueOnce(
      new Response('# Title\n\n![ext](https://elsewhere.example/a.png)', { status: 200 })
    );
    const el = document.createElement('scion-chat-message') as ScionChatMessage;
    el.body = 'See notes';
    el.attachmentRefs = [
      {
        id: 'att-md-1',
        name: 'notes.md',
        mime: 'text/markdown',
        size: 50,
      } satisfies AttachmentRefInfo,
    ];
    document.body.appendChild(el);
    await el.updateComplete;

    await vi.waitFor(async () => {
      await el.updateComplete;
      const preview = el.shadowRoot?.querySelector('scion-markdown-preview');
      expect(preview).not.toBeNull();
      expect(preview?.hasAttribute('same-origin-images')).toBe(true);
    });
  });
});

describe('scion-chat-message reactions (ptone/scion#10495)', () => {
  beforeEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
  });

  afterEach(() => {
    document.body.innerHTML = '';
    delete window.__SCION_FEATURES__;
  });

  const sampleReactions = {
    rev: 2,
    items: [
      {
        emoji: '👍',
        name: '+1',
        count: 3,
        mine: true,
        actors: [
          { kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T18:00:00Z' },
          { kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T18:01:00Z' },
          { kind: 'user', id: 'u3', name: 'Carol', reactedAt: '2026-12-01T18:02:00Z' },
        ],
      },
      {
        emoji: '🚀',
        name: 'rocket',
        count: 1,
        mine: false,
        actors: [{ kind: 'user', id: 'u2', name: 'Bob', reactedAt: '2026-12-01T18:03:00Z' }],
      },
    ],
  };

  it('hides reaction chips and add button when web.chat_reactions flag is off', async () => {
    const el = await mount('Ship it');
    el.messageId = 'msg-1';
    el.canReact = true;
    el.reactions = sampleReactions;
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.reactions')).toBeNull();
    expect(el.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();
  });

  it('renders chips with aria-pressed, aria-label, tooltip, and trailing add chip when enabled', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Ship it');
    el.messageId = 'msg-1';
    el.canReact = true;
    el.reactions = sampleReactions;
    await el.updateComplete;

    const chips = el.shadowRoot?.querySelectorAll<HTMLButtonElement>('.reaction-chip[data-emoji]');
    expect(chips?.length).toBe(2);
    expect(chips?.[0].getAttribute('aria-pressed')).toBe('true');
    expect(chips?.[0].getAttribute('aria-label')).toBe('👍 3 reactions, including you');
    expect(chips?.[0].getAttribute('title')).toBe('Alice, Bob, Carol');
    expect(chips?.[0].disabled).toBe(false);

    expect(chips?.[1].getAttribute('aria-pressed')).toBe('false');
    expect(chips?.[1].getAttribute('aria-label')).toBe('🚀 1 reaction');
    expect(chips?.[1].getAttribute('title')).toBe('Bob');

    expect(el.shadowRoot?.querySelector('.reaction-add-chip')).not.toBeNull();
    expect(el.shadowRoot?.querySelector('.reaction-add-chip sl-icon')?.getAttribute('name')).toBe(
      'emoji-smile'
    );
    expect(el.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();
  });

  it('hides reaction chips and add button when deletedAt is set', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Deleted');
    el.messageId = 'msg-1';
    el.canReact = true;
    el.reactions = sampleReactions;
    el.deletedAt = '2026-12-01T19:00:00Z';
    await el.updateComplete;

    expect(el.shadowRoot?.querySelector('.reactions')).toBeNull();
    expect(el.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();
  });

  it('renders disabled chips and no add buttons when canReact is false (read-only)', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Read only');
    el.messageId = 'msg-1';
    el.canReact = false;
    el.reactions = sampleReactions;
    await el.updateComplete;

    const events: unknown[] = [];
    el.addEventListener('reaction-toggle', (e) => events.push((e as CustomEvent).detail));

    const chips = el.shadowRoot?.querySelectorAll<HTMLButtonElement>('.reaction-chip[data-emoji]');
    expect(chips?.length).toBe(2);
    expect(chips?.[0].disabled).toBe(true);
    expect(el.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();
    expect(el.shadowRoot?.querySelector('.reaction-add-chip')).toBeNull();

    chips?.[0].click();
    expect(events).toHaveLength(0);
  });

  it('opens sl-popup 12-emoji picker from trailing add-chip, dispatches reaction-toggle on select, and closes on Escape', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Pick one');
    el.messageId = 'msg-42';
    el.canReact = true;
    el.reactions = sampleReactions;
    await el.updateComplete;

    const events: Array<{ messageId: string; emoji: string }> = [];
    el.addEventListener('reaction-toggle', (e) =>
      events.push((e as CustomEvent<{ messageId: string; emoji: string }>).detail)
    );

    expect(el.shadowRoot?.querySelector('.msg-react-btn')).toBeNull();
    const addChip = el.shadowRoot?.querySelector<HTMLButtonElement>('.reaction-add-chip');
    expect(addChip).not.toBeNull();
    addChip!.click();
    await el.updateComplete;

    const popup = el.shadowRoot?.querySelector('sl-popup');
    expect(popup).not.toBeNull();
    const pickerBtns = el.shadowRoot?.querySelectorAll<HTMLButtonElement>('.reaction-picker-btn');
    expect(pickerBtns?.length).toBe(12);

    // Clicking an emoji dispatches reaction-toggle and closes the picker.
    pickerBtns?.[3].click(); // 🎉
    await el.updateComplete;
    expect(events).toEqual([{ messageId: 'msg-42', emoji: '🎉' }]);
    expect(el.shadowRoot?.querySelector('sl-popup')).toBeNull();

    // Re-open and close with Escape.
    addChip!.click();
    await el.updateComplete;
    const grid = el.shadowRoot?.querySelector<HTMLElement>('.reaction-picker');
    expect(grid).not.toBeNull();
    grid!.dispatchEvent(new KeyboardEvent('keydown', { key: 'Escape', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot?.querySelector('sl-popup')).toBeNull();
  });

  it('uses top-end placement for right-aligned (.from-user) messages, top-start for .from-agent, and binds shift/flip boundaries to enclosing shadow host', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };

    // Mount inside a host element's shadow root (mirroring `<scion-chat-thread>`).
    const host = document.createElement('div');
    const hostShadow = host.attachShadow({ mode: 'open' });
    document.body.appendChild(host);
    try {
      const ownMsg = document.createElement('scion-chat-message') as ScionChatMessage;
      ownMsg.body = 'Own right-aligned message';
      ownMsg.messageId = 'msg-own';
      ownMsg.fromAgent = false;
      ownMsg.canReact = true;
      ownMsg.reactions = sampleReactions;
      hostShadow.appendChild(ownMsg);
      await ownMsg.updateComplete;

      // Both human and agent bubbles omit the inline toolbar button (ptone/scion#11363)
      // and open the chip picker via the trailing add-chip.
      expect(ownMsg.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();
      ownMsg.shadowRoot!.querySelector<HTMLButtonElement>('.reaction-add-chip')!.click();
      await ownMsg.updateComplete;
      const ownPopup = ownMsg.shadowRoot!.querySelector('sl-popup') as HTMLElement & {
        flipBoundary?: Element;
        shiftBoundary?: Element;
      };
      expect(ownPopup).not.toBeNull();
      expect(ownPopup.getAttribute('placement')).toBe('top-end');
      expect(ownPopup.getAttribute('shift-padding')).toBe('8');
      expect(ownPopup.shiftBoundary).toBe(host);
      expect(ownPopup.flipBoundary).toBe(host);

      const otherMsg = document.createElement('scion-chat-message') as ScionChatMessage;
      otherMsg.body = 'Left-aligned message from another participant';
      otherMsg.messageId = 'msg-other';
      otherMsg.fromAgent = true;
      otherMsg.canReact = true;
      otherMsg.reactions = sampleReactions;
      hostShadow.appendChild(otherMsg);
      await otherMsg.updateComplete;

      // Agent/left-aligned bubbles omit the inline toolbar button (ptone/scion#10932)
      // and open the chip picker via the trailing add-chip with top-start placement.
      expect(otherMsg.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();
      otherMsg.shadowRoot!.querySelector<HTMLButtonElement>('.reaction-add-chip')!.click();
      await otherMsg.updateComplete;
      const otherPopup = otherMsg.shadowRoot!.querySelector('sl-popup') as HTMLElement & {
        flipBoundary?: Element;
        shiftBoundary?: Element;
      };
      expect(otherPopup).not.toBeNull();
      expect(otherPopup.getAttribute('placement')).toBe('top-start');
      expect(otherPopup.shiftBoundary).toBe(host);
      expect(otherPopup.flipBoundary).toBe(host);
    } finally {
      host.remove();
    }
  });

  it('supports keyboard navigation (arrows, Home/End, Enter, Space, Escape) and focus return in the picker grid', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Keyboard picker');
    el.messageId = 'msg-kbd';
    el.canReact = true;
    el.reactions = sampleReactions;
    await el.updateComplete;

    const events: Array<{ messageId: string; emoji: string }> = [];
    el.addEventListener('reaction-toggle', (e) =>
      events.push((e as CustomEvent<{ messageId: string; emoji: string }>).detail)
    );

    expect(el.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();
    const addChip = el.shadowRoot!.querySelector<HTMLButtonElement>('.reaction-add-chip')!;
    expect(addChip.getAttribute('aria-haspopup')).toBe('grid');
    expect(addChip.getAttribute('aria-expanded')).toBe('false');

    // Open from trailing add-reaction chip: trigger reports aria-expanded=true.
    addChip.click();
    await el.updateComplete;
    expect(addChip.getAttribute('aria-expanded')).toBe('true');

    // Grid ARIA structure: role=grid -> 3 role=row -> 12 role=gridcell -> button.
    const grid = el.shadowRoot!.querySelector<HTMLElement>('.reaction-picker')!;
    expect(grid.getAttribute('role')).toBe('grid');
    expect(grid.getAttribute('aria-label')).toBe('Choose a reaction');
    expect(grid.querySelectorAll('[role="row"]').length).toBe(3);
    expect(grid.querySelectorAll('[role="gridcell"]').length).toBe(12);

    const btns = Array.from(grid.querySelectorAll<HTMLButtonElement>('.reaction-picker-btn'));
    expect(el.shadowRoot!.activeElement).toBe(btns[0]);
    expect(btns[0].tabIndex).toBe(0);
    expect(btns[1].tabIndex).toBe(-1);

    // ArrowRight -> index 1, ArrowDown -> index 5, ArrowLeft -> index 4, ArrowUp -> index 0.
    btns[0].dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.activeElement).toBe(btns[1]);
    expect(btns[1].tabIndex).toBe(0);

    btns[1].dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowDown', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.activeElement).toBe(btns[5]);

    btns[5].dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowLeft', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.activeElement).toBe(btns[4]);

    // End -> index 11 (🛑), Home -> index 0 (👍).
    btns[4].dispatchEvent(new KeyboardEvent('keydown', { key: 'End', bubbles: true }));
    await el.updateComplete;
    expect(el.shadowRoot!.activeElement).toBe(btns[11]);

    // Enter selects focused emoji, closes picker, and returns focus to the trigger.
    btns[11].dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await el.updateComplete;
    expect(events).toEqual([{ messageId: 'msg-kbd', emoji: '🛑' }]);
    expect(el.shadowRoot!.querySelector('sl-popup')).toBeNull();
    expect(addChip.getAttribute('aria-expanded')).toBe('false');
    expect(el.shadowRoot!.activeElement).toBe(addChip);

    // Re-open from trailing add-reaction chip and select with Space.
    addChip.click();
    await el.updateComplete;
    expect(addChip.getAttribute('aria-expanded')).toBe('true');

    const btns2 = Array.from(
      el.shadowRoot!.querySelectorAll<HTMLButtonElement>('.reaction-picker-btn')
    );
    btns2[0].dispatchEvent(new KeyboardEvent('keydown', { key: 'ArrowRight', bubbles: true }));
    await el.updateComplete;
    btns2[1].dispatchEvent(new KeyboardEvent('keydown', { key: ' ', bubbles: true }));
    await el.updateComplete;
    expect(events).toEqual([
      { messageId: 'msg-kbd', emoji: '🛑' },
      { messageId: 'msg-kbd', emoji: '👎' },
    ]);
    expect(el.shadowRoot!.querySelector('sl-popup')).toBeNull();
    expect(el.shadowRoot!.activeElement).toBe(addChip);

    // Re-open and press Escape: closes and returns focus to addChip.
    addChip.click();
    await el.updateComplete;
    el.shadowRoot!.querySelector<HTMLElement>('.reaction-picker')!.dispatchEvent(
      new KeyboardEvent('keydown', { key: 'Escape', bubbles: true })
    );
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('sl-popup')).toBeNull();
    expect(el.shadowRoot!.activeElement).toBe(addChip);
  });

  it('caps chip tooltip at 10 actor names followed by "and N others"', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Popular');
    el.messageId = 'msg-pop';
    el.canReact = true;
    const actors = Array.from({ length: 10 }, (_, i) => ({
      kind: 'user',
      id: `u${i + 1}`,
      name: `Member${i + 1}`,
      reactedAt: `2026-12-01T18:00:${String(i).padStart(2, '0')}Z`,
    }));
    el.reactions = {
      rev: 1,
      items: [{ emoji: '👍', name: '+1', count: 14, mine: true, actors }],
    };
    await el.updateComplete;

    const chip = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '.reaction-chip[data-emoji="👍"]'
    )!;
    expect(chip.getAttribute('title')).toBe(
      'Member1, Member2, Member3, Member4, Member5, Member6, Member7, Member8, Member9, Member10, and 4 others'
    );
  });

  it('moves focus to the actions button when keyboard removal drops the last reaction row', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Last reaction');
    el.messageId = 'msg-last';
    el.canReact = true;
    el.actionsEnabled = true;
    el.reactions = {
      rev: 1,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: true,
          actors: [{ kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T18:00:00Z' }],
        },
      ],
    };
    await el.updateComplete;

    // Simulate the parent thread clearing reactions when reaction-toggle fires.
    el.addEventListener('reaction-toggle', () => {
      el.reactions = { rev: 2, items: [] };
    });

    // Open picker from the trailing add-reaction chip (which disappears with the row).
    const addChip = el.shadowRoot!.querySelector<HTMLButtonElement>('.reaction-add-chip')!;
    addChip.click();
    await el.updateComplete;

    const thumbBtn = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '.reaction-picker-btn[data-emoji="👍"]'
    )!;
    thumbBtn.dispatchEvent(new KeyboardEvent('keydown', { key: 'Enter', bubbles: true }));
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.reactions')).toBeNull();
    const actionsBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.msg-actions')!;
    expect(el.shadowRoot!.activeElement).toBe(actionsBtn);
  });

  it('moves focus to the actions button when toggling the last reaction chip directly via keyboard', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Last chip direct toggle');
    el.messageId = 'msg-last-chip';
    el.canReact = true;
    el.actionsEnabled = true;
    el.reactions = {
      rev: 1,
      items: [
        {
          emoji: '👍',
          name: '+1',
          count: 1,
          mine: true,
          actors: [{ kind: 'user', id: 'u1', name: 'Alice', reactedAt: '2026-12-01T18:00:00Z' }],
        },
      ],
    };
    await el.updateComplete;

    el.addEventListener('reaction-toggle', () => {
      el.reactions = { rev: 2, items: [] };
    });

    const chip = el.shadowRoot!.querySelector<HTMLButtonElement>(
      '.reaction-chip[data-emoji="👍"]'
    )!;
    chip.focus();
    // Keyboard activation dispatches click with detail === 0.
    chip.dispatchEvent(new MouseEvent('click', { bubbles: true, detail: 0 }));
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.reactions')).toBeNull();
    const actionsBtn = el.shadowRoot!.querySelector<HTMLButtonElement>('.msg-actions')!;
    expect(el.shadowRoot!.activeElement).toBe(actionsBtn);
  });

  it('omits inline react button on agent bubbles, centers avatar on name, and floats actions to reclaim right padding (ptone/scion#10932)', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Agent reply with enough text to wrap around the three-dot menu.');
    el.messageId = 'msg-agent-1';
    el.fromAgent = true;
    el.showHeader = true;
    el.senderName = 'cl-dev';
    el.canReact = true;
    el.actionsEnabled = true;
    el.reactions = sampleReactions;
    await el.updateComplete;

    // Part 1: no inline emoji button on agent bubble, but reaction chips + trailing add chip still render.
    expect(el.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();
    expect(el.shadowRoot!.querySelector('.reactions')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.reaction-add-chip')).not.toBeNull();

    // Part 1: actions button is rendered before body inside .bubble-content so float: right wraps text.
    const bubbleContent = el.shadowRoot!.querySelector<HTMLElement>('.bubble-content')!;
    expect(bubbleContent.classList.contains('has-actions')).toBe(true);
    expect(bubbleContent.classList.contains('has-react')).toBe(false);
    expect(bubbleContent.firstElementChild?.classList.contains('msg-actions')).toBe(true);

    // Part 2 (Option A): avatar and bubble-header sit inside .agent-header-row above .bubble.
    const wrapper = el.shadowRoot!.querySelector<HTMLElement>('.message-wrapper')!;
    const headerRow = wrapper.querySelector<HTMLElement>('.agent-header-row');
    expect(headerRow).not.toBeNull();
    expect(headerRow!.querySelector('.avatar')).not.toBeNull();
    expect(headerRow!.querySelector('.bubble-header .sender-name')?.textContent).toBe('cl-dev');
    expect(headerRow!.nextElementSibling?.classList.contains('bubble')).toBe(true);

    // Grouped agent message: no header row and no .avatar-spacer gutter.
    el.showHeader = false;
    await el.updateComplete;
    expect(el.shadowRoot!.querySelector('.agent-header-row')).toBeNull();
    expect(el.shadowRoot!.querySelector('.avatar')).toBeNull();
    expect(el.shadowRoot!.querySelector('.avatar-spacer')).toBeNull();

    // CSS contracts for Option A + right-edge text wrap.
    const ctor = customElements.get('scion-chat-message') as typeof ScionChatMessage;
    const styles = ctor.styles;
    const css = Array.isArray(styles)
      ? styles.map((s) => s.cssText).join('\n')
      : (styles?.cssText ?? '');
    expect(css).toMatch(/\.message-wrapper\.from-agent\s*\{[^}]*flex-direction:\s*column/);
    expect(css).toMatch(/\.agent-header-row\s*\{[^}]*align-items:\s*center/);
    expect(css).toMatch(
      /\.bubble-content\.has-actions:not\(\.no-wrap-actions\)\s*\{[^}]*padding-right:\s*0\.75rem/
    );
    expect(css).toMatch(
      /\.bubble-content\.has-actions:not\(\.no-wrap-actions\)\s*>\s*\.msg-actions\s*\{[^}]*float:\s*right/
    );
    expect(css).not.toContain('.msg-react-btn');
    expect(css).not.toContain('.react-corner');
    expect(css).not.toContain('.has-react');
  });

  it('omits inline react button on human bubbles and floats actions to reclaim right padding (ptone/scion#11363)', async () => {
    window.__SCION_FEATURES__ = { 'web.chat_reactions': true };
    const el = await mount('Human message with enough text to wrap around the three-dot menu.');
    el.messageId = 'msg-human-1';
    el.fromAgent = false;
    el.showHeader = true;
    el.senderName = 'Preston';
    el.canReact = true;
    el.actionsEnabled = true;
    el.reactions = sampleReactions;
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();
    expect(el.shadowRoot!.querySelector('.reactions')).not.toBeNull();
    expect(el.shadowRoot!.querySelector('.reaction-add-chip')).not.toBeNull();

    const bubbleContent = el.shadowRoot!.querySelector<HTMLElement>('.bubble-content')!;
    expect(bubbleContent.classList.contains('has-actions')).toBe(true);
    expect(bubbleContent.classList.contains('has-react')).toBe(false);
    expect(bubbleContent.firstElementChild?.classList.contains('msg-actions')).toBe(true);

    // Attachment-only human bubble also omits the inline react button and react-corner/has-react classes.
    const attOnly = await mount('');
    attOnly.messageId = 'msg-human-att';
    attOnly.fromAgent = false;
    attOnly.canReact = true;
    attOnly.actionsEnabled = true;
    attOnly.attachments = ['/workspace/note.txt'];
    await attOnly.updateComplete;

    expect(attOnly.shadowRoot!.querySelector('.msg-react-btn')).toBeNull();
    const bubble = attOnly.shadowRoot!.querySelector<HTMLElement>('.bubble')!;
    expect(bubble.classList.contains('has-react')).toBe(false);
    expect(bubble.classList.contains('react-corner')).toBe(false);
    expect(bubble.classList.contains('actions-corner')).toBe(true);
  });

  it('uses overflow-wrap: break-word and keeps single-paragraph bodies inline beside floated actions (ptone/scion#12943)', () => {
    const ctor = customElements.get('scion-chat-message') as typeof ScionChatMessage;
    const styles = ctor.styles;
    const css = Array.isArray(styles)
      ? styles.map((s) => s.cssText).join('\n')
      : (styles?.cssText ?? '');
    expect(css).toMatch(/\.bubble-content\s*\{[^}]*overflow-wrap:\s*break-word/);
    expect(css).not.toMatch(/\.bubble-content\s*\{[^}]*word-break:\s*break-word/);
    expect(css).toMatch(
      /\.bubble-content\.has-actions:not\(\.no-wrap-actions\)\s*>\s*\.plain-text,\s*\.bubble-content\.has-actions:not\(\.no-wrap-actions\)\s*>\s*\.md-content:has\(>\s*p:only-child\),\s*\.bubble-content\.has-actions:not\(\.no-wrap-actions\)\s*>\s*\.md-content\s*>\s*p:only-child\s*\{[^}]*display:\s*inline/
    );
  });
});

describe('scion-chat-message human sender avatar (ptone/scion#12218)', () => {
  it('renders profile image via scion-chat-avatar when senderAvatarUrl is set', async () => {
    const el = await mount('Hi team');
    el.fromAgent = true;
    el.senderIsAgent = false;
    el.showHeader = true;
    el.sender = 'user:alice@example.com';
    el.senderId = 'u-alice';
    el.senderName = 'Alice Anderson';
    el.senderAvatarUrl = 'https://cdn.example.com/alice.png';
    await el.updateComplete;

    const chatAvatar = el.shadowRoot!.querySelector<ScionChatAvatar>('scion-chat-avatar.avatar');
    expect(chatAvatar).not.toBeNull();
    expect(el.shadowRoot!.querySelector('scion-agent-avatar')).toBeNull();
    await chatAvatar!.updateComplete;

    const img = chatAvatar!.shadowRoot!.querySelector<HTMLImageElement>('img');
    expect(img).not.toBeNull();
    expect(img!.getAttribute('src')).toBe('https://cdn.example.com/alice.png');
    expect(img!.getAttribute('alt')).toBe('Alice Anderson');
    expect(img!.getAttribute('referrerpolicy')).toBe('no-referrer');
  });

  it('falls back to initials when senderAvatarUrl is empty', async () => {
    const el = await mount('Hi team');
    el.fromAgent = true;
    el.senderIsAgent = false;
    el.showHeader = true;
    el.sender = 'user:alice@example.com';
    el.senderId = 'u-alice';
    el.senderName = 'Alice Anderson';
    el.senderAvatarUrl = '';
    await el.updateComplete;

    const chatAvatar = el.shadowRoot!.querySelector<ScionChatAvatar>('scion-chat-avatar.avatar');
    expect(chatAvatar).not.toBeNull();
    await chatAvatar!.updateComplete;

    expect(chatAvatar!.shadowRoot!.querySelector('img')).toBeNull();
    expect(chatAvatar!.shadowRoot!.querySelector('.avatar')?.textContent?.trim()).toBe('AA');
  });

  it('falls back to initials when the profile image fails to load', async () => {
    const el = await mount('Hi team');
    el.fromAgent = true;
    el.senderIsAgent = false;
    el.showHeader = true;
    el.sender = 'user:alice@example.com';
    el.senderId = 'u-alice';
    el.senderName = 'Alice Anderson';
    el.senderAvatarUrl = 'https://cdn.example.com/broken.png';
    await el.updateComplete;

    const chatAvatar = el.shadowRoot!.querySelector<ScionChatAvatar>('scion-chat-avatar.avatar')!;
    await chatAvatar.updateComplete;

    const img = chatAvatar.shadowRoot!.querySelector<HTMLImageElement>('img')!;
    expect(img).not.toBeNull();
    img.dispatchEvent(new Event('error'));
    await chatAvatar.updateComplete;

    expect(chatAvatar.shadowRoot!.querySelector('img')).toBeNull();
    expect(chatAvatar.shadowRoot!.querySelector('.avatar')?.textContent?.trim()).toBe('AA');
  });

  it('preserves deleted-sender styling and suppresses profile image on deleted human senders', async () => {
    const el = await mount('Past message');
    el.fromAgent = true;
    el.senderIsAgent = false;
    el.showHeader = true;
    el.sender = 'user:alice@example.com';
    el.senderId = 'u-alice';
    el.senderName = 'Alice Anderson';
    el.senderAvatarUrl = 'https://cdn.example.com/alice.png';
    el.senderDeleted = true;
    await el.updateComplete;

    const chatAvatar = el.shadowRoot!.querySelector<ScionChatAvatar>('scion-chat-avatar.avatar');
    expect(chatAvatar).not.toBeNull();
    expect(chatAvatar!.classList.contains('deleted')).toBe(true);
    expect(el.shadowRoot!.querySelector('.sender-name')?.classList.contains('deleted')).toBe(true);
    await chatAvatar!.updateComplete;
    expect(chatAvatar!.shadowRoot!.querySelector('img')).toBeNull();
    expect(chatAvatar!.shadowRoot!.querySelector('.avatar')?.textContent?.trim()).toBe('AA');
  });

  it('does not use scion-chat-avatar or senderAvatarUrl for agent senders', async () => {
    const el = await mount('Agent reply');
    el.fromAgent = true;
    el.senderIsAgent = true;
    el.showHeader = true;
    el.sender = 'agent:scout';
    el.senderId = 'a-scout';
    el.senderName = 'scout';
    el.agentSlug = 'scout';
    el.senderAvatarUrl = 'https://cdn.example.com/should-not-render.png';
    await el.updateComplete;

    expect(el.shadowRoot!.querySelector('scion-chat-avatar')).toBeNull();
    const divAvatar = el.shadowRoot!.querySelector<HTMLDivElement>('div.avatar');
    expect(divAvatar).not.toBeNull();
    expect(divAvatar!.textContent?.trim()).toBe('SC');
  });
});
