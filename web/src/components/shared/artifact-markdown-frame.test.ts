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

import { beforeAll, describe, expect, it } from 'vitest';

import type { ScionArtifactMarkdownFrame } from './artifact-markdown-frame.js';

/** The body of a frame document, without the styles. */
function body(doc: string): string {
  return doc.slice(doc.indexOf('<body'));
}

async function frameDoc(
  content: string,
  critic: string,
  props: Partial<ScionArtifactMarkdownFrame> = {},
  cssVars: Record<string, string> = {}
): Promise<string> {
  const el = document.createElement('scion-artifact-markdown-frame') as ScionArtifactMarkdownFrame;
  for (const [k, v] of Object.entries(cssVars)) {
    el.style.setProperty(k, v);
  }
  el.content = content;
  el.artifactId = 'a';
  el.seq = 1;
  el.entryPath = 'plan.md';
  el.critic = critic as ScionArtifactMarkdownFrame['critic'];
  Object.assign(el, props);
  document.body.appendChild(el);
  for (let i = 0; i < 20; i++) {
    await new Promise((r) => setTimeout(r, 0));
    await el.updateComplete;
  }
  const doc = el.shadowRoot!.querySelector('iframe')!.srcdoc;
  el.remove();
  return doc;
}

describe('artifact markdown frame: CriticMarkup', () => {
  beforeAll(async () => {
    const hd = (
      window as unknown as { happyDOM?: { settings: { disableIframePageLoading: boolean } } }
    ).happyDOM;
    if (hd) hd.settings.disableIframePageLoading = true;
    await import('./artifact-markdown-frame.js');
  });

  const src = 'We {~~ship~>launch~~} in Q3.{>>date?<<} {++Soon.++}';

  it('renders marks as elements and comments as numbered notes', async () => {
    const doc = await frameDoc(src, 'marks');
    expect(doc).toContain('<del class="critic-del">ship</del><ins class="critic-ins">launch</ins>');
    expect(doc).toContain('<sup class="critic-ref">1</sup>');
    expect(doc).toContain(
      '<span class="critic-note" id="comment-1"><span class="critic-note-n">1</span> date?</span>'
    );
    expect(doc).toContain('ins.critic-ins');
  });

  it('shows the clean and accepted projections without marks', async () => {
    const clean = await frameDoc(src, 'clean');
    expect(clean).toContain('We ship in Q3.');
    expect(body(clean)).not.toMatch(/launch|Soon|date\?|critic-ref/);
    const accept = await frameDoc(src, 'accept');
    expect(accept).toContain('We launch in Q3. Soon.');
    expect(body(accept)).not.toMatch(/ship|date\?|critic-ref/);
  });

  it('leaves marks as written when off', async () => {
    const doc = await frameDoc(src, 'off');
    expect(doc).toContain('{&gt;&gt;date?&lt;&lt;} {++Soon.++}');
    expect(doc).not.toMatch(/class="critic-(ins|del|ref|note)"/);
  });

  it('keeps raw HTML inside marks as text', async () => {
    // Marks become elements before the shared sanitizer runs; raw HTML in
    // their content is escaped like raw HTML anywhere in the markdown.
    const doc = await frameDoc('{++<img src=x onerror=alert(1)>++}', 'marks');
    expect(doc).toContain('<ins class="critic-ins">&lt;img src=x onerror=alert(1)&gt;</ins>');
    expect(doc).not.toContain('<img');
  });

  it('keeps marks in link targets, titles and image alt text out of the markup', async () => {
    const doc = body(
      await frameDoc(
        '[li{++nk++}](https://example.com/a{++b++} "t{>>c<<}") ![al{--t--}](img.png)',
        'marks'
      )
    );
    // No element is opened inside an attribute value, and no sentinel
    // character is left in one.
    for (const m of doc.matchAll(/="([^"]*)"/g)) {
      expect(m[1]).not.toMatch(/<|[\uE000-\uE007]/);
    }
    expect(doc).toContain('href="https://example.com/ab"');
    expect(doc).toContain('li<ins class="critic-ins">nk</ins>');
  });

  it('shows notes with their author, a side note, and the margin layout when asked', async () => {
    const wide = body(
      await frameDoc('a{>>c<<}', 'marks', {
        noteAuthor: 'Alex <R>',
        sideNote: 'Side & note',
        marginNotes: true,
      })
    );
    expect(wide).toContain('<body class="notes-margin">');
    expect(wide).toContain('<aside class="critic-side">Side &amp; note</aside>');
    expect(wide).toContain('1 · Alex &lt;R&gt;');
    const narrow = body(
      await frameDoc('a{>>c<<}', 'marks', { sideNote: 'x', sideNoteEmpty: true })
    );
    expect(narrow).toContain('<body><aside class="critic-side empty">x</aside>');
    // Published versions (critic off) show neither.
    const off = body(await frameDoc('a', 'off', { sideNote: 'x', marginNotes: true }));
    expect(off).not.toContain('critic-side');
    expect(off).not.toContain('notes-margin');
  });

  it('forwards --scion-radius-sm and --scion-radius tokens into the preview iframe document', async () => {
    const squareDoc = await frameDoc(
      '`inline`\n\n```\nblock\n```',
      'marks',
      {},
      { '--scion-radius-sm': '0', '--scion-radius': '0' }
    );
    expect(squareDoc).toContain('border-radius:0;border:1px solid');
    expect(squareDoc).toContain('border-radius:0;padding:1rem');
    expect(squareDoc).not.toContain('border-radius:0.25rem');
    expect(squareDoc).not.toContain('border-radius:0.5rem');

    const roundedDoc = await frameDoc(
      '`inline`\n\n```\nblock\n```',
      'marks',
      {},
      { '--scion-radius-sm': '0.375rem', '--scion-radius': '0.75rem' }
    );
    expect(roundedDoc).toContain('border-radius:0.375rem;border:1px solid');
    expect(roundedDoc).toContain('border-radius:0.75rem;padding:1rem');
  });

  it('updates preview iframe theme when document theme toggles between dark and light', async () => {
    const root = document.documentElement;
    const prevTheme = root.getAttribute('data-theme');
    const prevDarkClass = root.classList.contains('sl-theme-dark');

    const el = document.createElement(
      'scion-artifact-markdown-frame'
    ) as ScionArtifactMarkdownFrame;
    const applyTokens = (dark: boolean): void => {
      // HappyDOM caches descendant stylesheet custom properties when only an
      // ancestor attribute changes, so update the host's custom properties
      // alongside the root theme attributes; the rebuild itself is triggered
      // solely by the MutationObserver on document.documentElement.
      el.style.setProperty('--scion-surface', dark ? '#1e293b' : '#ffffff');
      el.style.setProperty('--scion-text', dark ? '#f1f5f9' : '#1e293b');
      root.setAttribute('data-theme', dark ? 'dark' : 'light');
      root.classList.toggle('sl-theme-dark', dark);
    };

    try {
      // Start in dark mode
      applyTokens(true);

      el.content = '# Heading\n\nBody text.';
      el.artifactId = 'a';
      el.seq = 1;
      el.entryPath = 'design.md';
      document.body.appendChild(el);
      for (let i = 0; i < 20; i++) {
        await new Promise((r) => setTimeout(r, 0));
        await el.updateComplete;
      }

      const darkDoc = el.shadowRoot!.querySelector('iframe')!.srcdoc;
      expect(darkDoc).toContain('color-scheme:dark;background:#1e293b;color:#f1f5f9');

      // Toggle to light mode
      applyTokens(false);
      for (let i = 0; i < 20; i++) {
        await new Promise((r) => setTimeout(r, 0));
        await el.updateComplete;
      }

      const lightDoc = el.shadowRoot!.querySelector('iframe')!.srcdoc;
      expect(lightDoc).toContain('color-scheme:light;background:#ffffff;color:#1e293b');

      // Toggle back to dark mode
      applyTokens(true);
      for (let i = 0; i < 20; i++) {
        await new Promise((r) => setTimeout(r, 0));
        await el.updateComplete;
      }

      const darkAgainDoc = el.shadowRoot!.querySelector('iframe')!.srcdoc;
      expect(darkAgainDoc).toContain('color-scheme:dark;background:#1e293b;color:#f1f5f9');
    } finally {
      el.remove();
      if (prevTheme === null) root.removeAttribute('data-theme');
      else root.setAttribute('data-theme', prevTheme);
      root.classList.toggle('sl-theme-dark', prevDarkClass);
    }
  });

  it('rebuilds preview iframe theme when prefers-color-scheme media query changes', async () => {
    const listeners = new Set<() => void>();
    const origMatchMedia = window.matchMedia;
    window.matchMedia = ((query: string) =>
      ({
        matches: false,
        media: query,
        addEventListener: (_ev: string, fn: () => void) => listeners.add(fn),
        removeEventListener: (_ev: string, fn: () => void) => listeners.delete(fn),
      }) as unknown as MediaQueryList) as typeof window.matchMedia;

    const el = document.createElement(
      'scion-artifact-markdown-frame'
    ) as ScionArtifactMarkdownFrame;
    try {
      el.style.setProperty('--scion-surface', '#ffffff');
      el.style.setProperty('--scion-text', '#1e293b');
      el.content = 'Hello';
      el.artifactId = 'a';
      el.seq = 1;
      el.entryPath = 'design.md';
      document.body.appendChild(el);
      for (let i = 0; i < 20; i++) {
        await new Promise((r) => setTimeout(r, 0));
        await el.updateComplete;
      }
      expect(el.shadowRoot!.querySelector('iframe')!.srcdoc).toContain(
        'color-scheme:light;background:#ffffff;color:#1e293b'
      );

      el.style.setProperty('color-scheme', 'dark');
      el.style.setProperty('--scion-surface', '#1e293b');
      el.style.setProperty('--scion-text', '#f1f5f9');
      for (const fn of listeners) fn();
      for (let i = 0; i < 20; i++) {
        await new Promise((r) => setTimeout(r, 0));
        await el.updateComplete;
      }
      expect(el.shadowRoot!.querySelector('iframe')!.srcdoc).toContain(
        'color-scheme:dark;background:#1e293b;color:#f1f5f9'
      );
    } finally {
      el.remove();
      window.matchMedia = origMatchMedia;
    }
    expect(listeners.size).toBe(0);
  });

  it('emits artifact-open-preview when clicking attachment or container-path links inside the frame', async () => {
    const ATT_ID = '11111111-2222-3333-4444-555555555555';
    const el = document.createElement(
      'scion-artifact-markdown-frame'
    ) as ScionArtifactMarkdownFrame;
    el.content = `[Attach](scion://attachment/${ATT_ID}) and /scion-volumes/shared/notes.md`;
    el.artifactId = 'a';
    el.seq = 1;
    el.entryPath = 'doc.md';
    el.projectId = 'proj-1';

    const events: unknown[] = [];
    el.addEventListener('artifact-open-preview', (e) => {
      events.push((e as CustomEvent).detail);
    });

    document.body.appendChild(el);
    try {
      for (let i = 0; i < 20; i++) {
        await new Promise((r) => setTimeout(r, 0));
        await el.updateComplete;
      }

      const iframe = el.shadowRoot!.querySelector('iframe')!;
      expect(iframe.srcdoc).toContain(`data-scion-attachment-id="${ATT_ID}"`);
      expect(iframe.srcdoc).toContain('data-scion-file-path="/scion-volumes/shared/notes.md"');

      // Simulate iframe contentDocument and load event (HappyDOM disables iframe loading).
      const mockDoc = document.implementation.createHTMLDocument('preview');
      mockDoc.body.innerHTML =
        `<a href="#" data-scion-attachment-id="${ATT_ID}">Attach</a>` +
        `<a href="#" data-scion-file-path="/scion-volumes/shared/notes.md">/scion-volumes/shared/notes.md</a>`;
      Object.defineProperty(iframe, 'contentDocument', {
        configurable: true,
        get: () => mockDoc,
      });
      iframe.dispatchEvent(new Event('load'));

      const attAnchor = mockDoc.querySelector('a[data-scion-attachment-id]')!;
      const attClick = new MouseEvent('click', { bubbles: true, cancelable: true });
      attAnchor.dispatchEvent(attClick);
      expect(attClick.defaultPrevented).toBe(true);

      const pathAnchor = mockDoc.querySelector('a[data-scion-file-path]')!;
      const pathClick = new MouseEvent('click', { bubbles: true, cancelable: true });
      pathAnchor.dispatchEvent(pathClick);
      expect(pathClick.defaultPrevented).toBe(true);

      expect(events).toEqual([
        { kind: 'attachment', id: ATT_ID },
        {
          kind: 'path',
          containerPath: '/scion-volumes/shared/notes.md',
          location: { kind: 'shared-dir', dirName: 'shared', filePath: 'notes.md' },
          name: 'notes.md',
        },
      ]);
    } finally {
      el.remove();
    }
  });
});
